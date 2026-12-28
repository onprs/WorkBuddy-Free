package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func okSSE(content string) string {
	return fmt.Sprintf("data: {\"id\":\"chatcmpl-ok\",\"model\":\"m\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n"+
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"+
		"data: [DONE]\n\n", content)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCrossAccountRetryOnRecoverableErrors(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		body         string
		transportErr bool
		wantState    string
	}{
		{name: "402_exhausted", status: http.StatusPaymentRequired, body: `{"code":402,"msg":"no quota"}`, wantState: "Exhausted"},
		{name: "429_rate_limited", status: http.StatusTooManyRequests, body: `{"code":429,"msg":"rate limit"}`, wantState: "RateLimited"},
		{name: "503_unavailable", status: http.StatusServiceUnavailable, body: `{"code":503,"msg":"busy"}`, wantState: "Error"},
		{name: "403_11140_restricted", status: http.StatusForbidden, body: `{"code":11140,"msg":"restricted"}`, wantState: "Invalid"},
		{name: "400_11128_channel", status: http.StatusBadRequest, body: `{"code":11128,"msg":"request illegal"}`, wantState: "Error"},
		{name: "401_unauthorized", status: http.StatusUnauthorized, body: `{"code":401,"msg":"expired"}`, wantState: "Invalid"},
		{name: "transport_error", transportErr: true, wantState: "Error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var aCalls, bCalls atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				switch r.URL.Path {
				case "/v3/config":
					_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"m"}]}}`)
				case "/v2/chat/completions":
					if auth == "Bearer tok-a" {
						aCalls.Add(1)
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
						return
					}
					if auth == "Bearer tok-b" {
						bCalls.Add(1)
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, okSSE("from-b"))
						return
					}
					w.WriteHeader(http.StatusUnauthorized)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			db, err := store.Open(t.TempDir()+"/retry.db", []byte("0123456789abcdef0123456789abcdef"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.SaveAccount(credential.Credential{ID: "intl:a", Region: "intl", UID: "a", AccessToken: "tok-a", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			if err := db.SaveAccount(credential.Credential{ID: "intl:b", Region: "intl", UID: "b", AccessToken: "tok-b", Enabled: true}); err != nil {
				t.Fatal(err)
			}

			client := provider.New(time.Second)
			baseClient := upstream.Client()
			if tc.transportErr {
				baseTransport := baseClient.Transport
				client.HTTP = &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/v2/chat/completions" && r.Header.Get("Authorization") == "Bearer tok-a" {
							aCalls.Add(1)
							return nil, errors.New("dial tcp: connection reset by peer")
						}
						return baseTransport.RoundTrip(r)
					}),
				}
			} else {
				client.HTTP = baseClient
			}
			client.Bases["intl"] = upstream.URL

			gw := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			rec := httptest.NewRecorder()
			gw.Chat(rec, req, "req-1", "key-1", []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))

			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-b") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if aCalls.Load() != 1 || bCalls.Load() != 1 {
				t.Fatalf("calls a=%d b=%d, want 1/1", aCalls.Load(), bCalls.Load())
			}
			states, err := db.AccountStates(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if states["intl:a"].Status != tc.wantState {
				t.Fatalf("account a state = %+v, want %q", states["intl:a"], tc.wantState)
			}
			if total, counts := gw.Concurrency(); total != 0 || len(counts) != 0 {
				t.Fatalf("leaked concurrency slots: total=%d counts=%v", total, counts)
			}
		})
	}
}

func TestCrossAccountRetryBoundedAndSkipsNonRetryableErrors(t *testing.T) {
	var attempts atomic.Int32
	mode := "503"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"m"}]}}`)
		case "/v2/chat/completions":
			attempts.Add(1)
			if mode == "503" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"code":503,"msg":"unavailable"}`)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11115,"msg":"context too long"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := store.Open(t.TempDir()+"/bound.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := range 5 {
		id := fmt.Sprintf("a%d", i)
		if err := db.SaveAccount(credential.Credential{ID: "intl:" + id, Region: "intl", UID: id, AccessToken: "tok-" + id, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["intl"] = upstream.URL
	gw := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))

	// 5 个候选账号全部 503，最多尝试 3 次
	rec := httptest.NewRecorder()
	gw.Chat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "req-bound", "k1", []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	if rec.Code != http.StatusServiceUnavailable || attempts.Load() != 3 {
		t.Fatalf("bounded retry: status=%d attempts=%d, want 503 / 3", rec.Code, attempts.Load())
	}

	// 重置健康状态，测试 400/11115 不跨号重试
	for i := range 5 {
		_ = db.SetAccountHealth(t.Context(), fmt.Sprintf("intl:a%d", i), "Active", "", time.Time{})
	}
	mode = "11115"
	attempts.Store(0)
	rec2 := httptest.NewRecorder()
	gw.Chat(rec2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "req-ctx", "k1", []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	if rec2.Code != http.StatusBadRequest || attempts.Load() != 1 {
		t.Fatalf("non-retryable 11115: status=%d attempts=%d, want 400 / 1", rec2.Code, attempts.Load())
	}
}

func TestNegativeCache11158And11166RetryAndCatalogFiltering(t *testing.T) {
	var aProCalls, bProCalls, aOfflineCalls, bOfflineCalls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"good"},{"id":"pro-only"},{"id":"offline-m"}]}}`)
		case "/v2/chat/completions":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.Model {
			case "pro-only":
				if auth == "Bearer tok-a" {
					aProCalls.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"code":11158,"msg":"not in plan"}`)
					return
				}
				bProCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, okSSE("pro-ok"))
			case "offline-m":
				if auth == "Bearer tok-a" {
					aOfflineCalls.Add(1)
				} else {
					bOfflineCalls.Add(1)
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"code":11166,"msg":"model offline"}`)
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, okSSE("good-ok"))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := store.Open(t.TempDir()+"/neg.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "intl:a", Region: "intl", UID: "a", AccessToken: "tok-a", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAccount(credential.Credential{ID: "intl:b", Region: "intl", UID: "b", AccessToken: "tok-b", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["intl"] = upstream.URL
	gw := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	gw.nowFn = func() time.Time { return now }

	// 11158：A 返回套餐不支持，当次自动切到 B 成功，后续请求不再命中 A
	rec := httptest.NewRecorder()
	gw.Chat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "r1", "k1", []byte(`{"model":"pro-only","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pro-ok") {
		t.Fatalf("11158 failover failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec2 := httptest.NewRecorder()
	gw.Chat(rec2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "r2", "k1", []byte(`{"model":"pro-only","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	if rec2.Code != http.StatusOK || aProCalls.Load() != 1 || bProCalls.Load() != 2 {
		t.Fatalf("negative cache did not skip account a: a=%d b=%d status=%d", aProCalls.Load(), bProCalls.Load(), rec2.Code)
	}
	// 账号 A 自身仍保持 Active，可正常调用 good 模型
	states, _ := db.AccountStates(context.Background())
	if states["intl:a"].Status != "Active" {
		t.Fatalf("11158 should not degrade whole account: %+v", states["intl:a"])
	}

	// 11166：两个账号均报下线后，/v1/models 自动过滤该下线模型
	rec3 := httptest.NewRecorder()
	gw.Chat(rec3, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "r3", "k1", []byte(`{"model":"offline-m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	if rec3.Code != http.StatusBadRequest || !strings.Contains(rec3.Body.String(), "upstream_model_offline") {
		t.Fatalf("11166 response: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	if aOfflineCalls.Load() != 1 || bOfflineCalls.Load() != 1 {
		t.Fatalf("11166 should have retried across both accounts: a=%d b=%d", aOfflineCalls.Load(), bOfflineCalls.Load())
	}

	models, _, err := gw.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.ID == "offline-m" {
			t.Fatalf("offline model was not filtered from /v1/models: %#v", models)
		}
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 remaining models (good, pro-only), got %#v", models)
	}

	// TTL 过期后负缓存失效，模型恢复可见
	now = now.Add(modelNegTTL + time.Minute)
	modelsAfter, _, err := gw.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(modelsAfter) != 3 {
		t.Fatalf("expected negative cache expiry to restore catalog, got %#v", modelsAfter)
	}
}

func TestStickyFailoverAndStrictModesInGateway(t *testing.T) {
	failA := ""
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"m"}]}}`)
		case "/v2/chat/completions":
			if auth == "Bearer tok-a" && failA != "" {
				if failA == "402" {
					w.WriteHeader(http.StatusPaymentRequired)
					_, _ = io.WriteString(w, `{"code":402,"msg":"exhausted"}`)
					return
				}
				if failA == "429" {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"code":429,"msg":"limited"}`)
					return
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if auth == "Bearer tok-a" {
				_, _ = io.WriteString(w, okSSE("reply-a"))
			} else {
				_, _ = io.WriteString(w, okSSE("reply-b"))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := store.Open(t.TempDir()+"/sticky.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "intl:a", Region: "intl", UID: "a", AccessToken: "tok-a", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAccount(credential.Credential{ID: "intl:b", Region: "intl", UID: "b", AccessToken: "tok-b", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["intl"] = upstream.URL
	gw := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err := gw.LoadConfiguration(context.Background()); err != nil {
		t.Fatal(err)
	}

	callSticky := func(session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("X-Session-ID", session)
		rec := httptest.NewRecorder()
		gw.Chat(rec, req, "req-"+session, "key-1", []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		return rec
	}

	// 1. 建立粘性绑定到 A
	r1 := callSticky("s-failover")
	if r1.Code != http.StatusOK || !strings.Contains(r1.Body.String(), "reply-a") {
		t.Fatalf("initial sticky call = %d %s", r1.Code, r1.Body.String())
	}

	// 2. 瞬时 429 在粘性会话下不静默迁移，返回 429
	failA = "429"
	r429 := callSticky("s-failover")
	if r429.Code != http.StatusTooManyRequests {
		t.Fatalf("transient 429 on sticky should not silently migrate: %d %s", r429.Code, r429.Body.String())
	}
	_ = db.SetAccountHealth(context.Background(), "intl:a", "Active", "", time.Time{})

	// 3. A 返回 402 耗尽：默认 failover 模式在当次请求即自动解绑并切换到 B
	failA = "402"
	r402 := callSticky("s-failover")
	if r402.Code != http.StatusOK || !strings.Contains(r402.Body.String(), "reply-b") {
		t.Fatalf("failover on 402 failed: %d %s", r402.Code, r402.Body.String())
	}

	// 4. 切回 strict 模式：绑定到 B 后将 B 停用，严格模式不切换返回 503
	failA = ""
	_ = db.SetAccountHealth(context.Background(), "intl:a", "Active", "", time.Time{})
	if _, err := gw.ChangeSettings(context.Background(), func(s *store.Settings) { s.StickyMode = "strict" }); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if err := db.PatchAccount(context.Background(), "intl:b", store.AccountPatch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	rStrict := callSticky("s-failover")
	if rStrict.Code != http.StatusServiceUnavailable {
		t.Fatalf("strict sticky mode should return 503 when bound account disabled: %d %s", rStrict.Code, rStrict.Body.String())
	}
}

func TestImageCapabilityRoutingAndRejection(t *testing.T) {
	var seenImageBody string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[
				{"id":"vision-m","supportsImages":true,"supportsReasoning":true,"supportsToolCall":true},
				{"id":"text-only-m","supportsImages":false,"disabledMultimodal":true,"supportsToolCall":true}
			]}}`)
		case "/v2/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			seenImageBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, okSSE("red"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := store.Open(t.TempDir()+"/vision.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "intl:v1", Region: "intl", UID: "v1", AccessToken: "tok-v1", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["intl"] = upstream.URL
	gw := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))

	models, _, err := gw.Models(context.Background())
	if err != nil || len(models) != 2 {
		t.Fatalf("models = %#v err=%v", models, err)
	}
	byID := map[string]provider.Model{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if byID["vision-m"].SupportsImages == nil || !*byID["vision-m"].SupportsImages {
		t.Fatalf("vision-m supports_images missing: %#v", byID["vision-m"])
	}
	if byID["text-only-m"].SupportsImages == nil || *byID["text-only-m"].SupportsImages {
		t.Fatalf("text-only-m should report supports_images=false: %#v", byID["text-only-m"])
	}

	// 文本模型收到图片请求直接返回 400 unsupported_content
	imgPayload := []byte(`{"model":"text-only-m","messages":[{"role":"user","content":[{"type":"text","text":"color?"},{"type":"image_url","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"stream":false}`)
	recNoVis := httptest.NewRecorder()
	gw.Chat(recNoVis, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "req-novis", "k1", imgPayload)
	if recNoVis.Code != http.StatusBadRequest || !strings.Contains(recNoVis.Body.String(), "unsupported_content") {
		t.Fatalf("expected 400 unsupported_content for text-only model, got %d %s", recNoVis.Code, recNoVis.Body.String())
	}

	// 识图模型放行并将字符串简写 image_url 规范化为对象 {"url": ...}
	imgVisionPayload := []byte(`{"model":"vision-m","messages":[{"role":"user","content":[{"type":"text","text":"color?"},{"type":"image_url","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"stream":false}`)
	recVis := httptest.NewRecorder()
	gw.Chat(recVis, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "req-vis", "k1", imgVisionPayload)
	if recVis.Code != http.StatusOK || !strings.Contains(seenImageBody, `"image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}`) {
		t.Fatalf("vision request failed: code=%d upstream_body=%s resp=%s", recVis.Code, seenImageBody, recVis.Body.String())
	}
}
