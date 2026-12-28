package api

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/adminauth"
	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func authenticatedAdmin(t *testing.T, service *adminauth.Service) *http.Cookie {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://management.test/admin/session/setup", strings.NewReader(`{"token":"setup-secret","password":"correct horse battery"}`))
	request.Header.Set("Origin", "http://management.test")
	recorder := httptest.NewRecorder()
	service.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("administrator setup returned %d: %s", recorder.Code, recorder.Body.String())
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == "workbuddy_admin" {
			return cookie
		}
	}
	t.Fatal("administrator session cookie was not issued")
	return nil
}

func TestAdminAPIErrorPreservesUpstreamCode(t *testing.T) {
	response := httptest.NewRecorder()
	apiError(response, &provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11128, Message: "private upstream detail"})
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusBadGateway)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "upstream_error" || !strings.Contains(body.Error.Message, "11128") || strings.Contains(body.Error.Message, "private upstream detail") {
		t.Fatalf("unexpected sanitized error: %#v", body.Error)
	}
}

func TestAdminSessionAndModelChatFlow(t *testing.T) {
	var chats atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			if r.Header.Get("Authorization") != "Bearer access-secret-123456" {
				t.Errorf("catalog authorization missing")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"mock-model","name":"Mock"}]}}`)
		case "/v2/chat/completions":
			chats.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-test\",\"model\":\"mock-model\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	db := testStore(t)
	if err := db.SaveAccount(credential.Credential{ID: "cn:test-user", Region: "cn", UID: "test-user", AccessToken: "access-secret-123456", RefreshToken: "refresh-secret-123456", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	_, apiKey, err := db.CreateAPIKey("integration")
	if err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	gateway := gate.New(db, client, nil)
	if err := gateway.LoadConfiguration(t.Context()); err != nil {
		t.Fatal(err)
	}
	auth := adminauth.New(db, "setup-secret", false)
	cookie := authenticatedAdmin(t, auth)
	service := &Server{Store: db, Gateway: gateway, Provider: client, Auth: auth}
	management := httptest.NewServer(service.ManagementHandler())
	defer management.Close()
	modelAPI := httptest.NewServer(service.APIHandler())
	defer modelAPI.Close()

	adminRequest := func(method, path, body string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(method, management.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.AddCookie(cookie)
		request.Header.Set("Origin", management.URL)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := adminRequest(http.MethodGet, "/admin/api/accounts", "")
	var listing struct {
		Items []credential.Metadata `json:"items"`
	}
	if err := json.NewDecoder(response.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || len(listing.Items) != 1 || listing.Items[0].AccessToken == "access-secret-123456" {
		t.Fatalf("account list exposed secret or failed: %d %#v", response.StatusCode, listing)
	}
	unauthorized, err := http.Get(modelAPI.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", unauthorized.StatusCode)
	}
	_ = unauthorized.Body.Close()

	request, _ := http.NewRequest(http.MethodGet, modelAPI.URL+"/v1/models", nil)
	request.Header.Set("Authorization", "Bearer "+apiKey)
	catalog, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var catalogBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(catalog.Body).Decode(&catalogBody); err != nil {
		t.Fatal(err)
	}
	_ = catalog.Body.Close()
	if catalog.StatusCode != http.StatusOK || len(catalogBody.Data) != 1 || catalogBody.Data[0].ID != "mock-model" {
		t.Fatalf("catalog=%#v status=%d", catalogBody, catalog.StatusCode)
	}

	request, _ = http.NewRequest(http.MethodPost, modelAPI.URL+"/v1/chat/completions", strings.NewReader(`{"model":"mock-model","messages":[{"role":"user","content":"hi"}],"stream":null}`))
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	completion, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Total int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(completion.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	_ = completion.Body.Close()
	if completion.StatusCode != http.StatusOK || chats.Load() != 1 || result.Choices[0].Message.Content != "hello" || result.Usage.Total != 3 {
		t.Fatalf("completion status=%d chats=%d response=%#v", completion.StatusCode, chats.Load(), result)
	}
}

func TestUnsupportedProtocolAndEmptyAccountAreExplicit(t *testing.T) {
	db := testStore(t)
	_, apiKey, err := db.CreateAPIKey("test")
	if err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	service := &Server{Store: db, Gateway: gate.New(db, client, nil), Provider: client}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hello"}`))
	request.Header.Set("Authorization", "Bearer "+apiKey)
	recorder := httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable && recorder.Code != http.StatusBadGateway {
		t.Fatalf("Responses without account returned %d: %s", recorder.Code, recorder.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+apiKey)
	recorder = httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("count_tokens status=%d", recorder.Code)
	}
}

func TestImportKeepsSuccessfulBatchRows(t *testing.T) {
	db := testStore(t)
	client := provider.New(time.Second)
	service := &Server{Store: db, Gateway: gate.New(db, client, nil), Provider: client, Auth: adminauth.New(db, "setup-secret", false)}
	cookie := authenticatedAdmin(t, service.Auth)
	request := httptest.NewRequest(http.MethodPost, "http://management.test/admin/api/accounts/import", strings.NewReader(`{"region":"cn","credential":[{"uid":"one","accessToken":"access-token-one-123456"},{"uid":"two","refreshToken":"refresh-only"}]}`))
	request.AddCookie(cookie)
	request.Header.Set("Origin", "http://management.test")
	recorder := httptest.NewRecorder()
	service.ManagementHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"succeeded":1`) || !strings.Contains(recorder.Body.String(), `"failed":1`) {
		t.Fatalf("batch=%d %s", recorder.Code, recorder.Body.String())
	}
	accounts, err := db.ListAccounts()
	if err != nil || len(accounts) != 1 || accounts[0].UID != "one" {
		t.Fatalf("accounts=%#v err=%v", accounts, err)
	}
}

func TestAPIKeyIsolationAndProtocolCompatEndToEnd(t *testing.T) {
	var seenToolChoice string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v3/config":
			if auth == "Bearer tok-cn" {
				_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"cn-model"}]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"intl-model"}]}}`)
		case "/v2/chat/completions":
			var bodyReader io.Reader = r.Body
			if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
				gz, err := gzip.NewReader(r.Body)
				if err != nil {
					t.Errorf("gzip reader: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer gz.Close()
				bodyReader = gz
			}
			var body struct {
				ToolChoice any `json:"tool_choice"`
			}
			_ = json.NewDecoder(bodyReader).Decode(&body)
			if s, ok := body.ToolChoice.(string); ok {
				seenToolChoice = s
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if auth == "Bearer tok-cn" {
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"model\":\"cn-model\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"plan\",\"content\":\"cn-ok\"},\"finish_reason\":null}]}\n\n")
			} else {
				_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"model\":\"intl-model\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"intl-plan\",\"content\":\"intl-ok\"},\"finish_reason\":null}]}\n\n")
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db := testStore(t)
	if err := db.SaveAccount(credential.Credential{ID: "cn:u1", Region: "cn", UID: "u1", AccessToken: "tok-cn", Group: "free", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAccount(credential.Credential{ID: "intl:u2", Region: "intl", UID: "u2", AccessToken: "tok-intl", Group: "pro", Tags: []string{"paid"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	_, cnKey, err := db.CreateAPIKeyWithScope("cn-only", store.APIKeyScope{AllowedRegions: []string{"cn"}})
	if err != nil {
		t.Fatal(err)
	}
	_, paidKey, err := db.CreateAPIKeyWithScope("paid-only", store.APIKeyScope{AllowedGroups: []string{"paid"}})
	if err != nil {
		t.Fatal(err)
	}

	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	client.Bases["intl"] = upstream.URL
	gw := gate.New(db, client, nil)
	if err := gw.LoadConfiguration(t.Context()); err != nil {
		t.Fatal(err)
	}
	service := &Server{Store: db, Gateway: gw, Provider: client}
	handler := service.APIHandler()

	// 1. 按 API Key 隔离 /v1/models
	reqModels := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqModels.Header.Set("Authorization", "Bearer "+cnKey)
	recModels := httptest.NewRecorder()
	handler.ServeHTTP(recModels, reqModels)
	if recModels.Code != 200 || !strings.Contains(recModels.Body.String(), "cn-model") || strings.Contains(recModels.Body.String(), "intl-model") {
		t.Fatalf("cnKey models not isolated: %d %s", recModels.Code, recModels.Body.String())
	}

	reqModels2 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqModels2.Header.Set("Authorization", "Bearer "+paidKey)
	recModels2 := httptest.NewRecorder()
	handler.ServeHTTP(recModels2, reqModels2)
	if recModels2.Code != 200 || !strings.Contains(recModels2.Body.String(), "intl-model") || strings.Contains(recModels2.Body.String(), "cn-model") {
		t.Fatalf("paidKey models not isolated: %d %s", recModels2.Code, recModels2.Body.String())
	}

	// 2. cnKey 尝试调用 intl-model 返回 404
	reqCross := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"intl-model","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	reqCross.Header.Set("Authorization", "Bearer "+cnKey)
	recCross := httptest.NewRecorder()
	handler.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("cross-scope model call should fail 404, got %d %s", recCross.Code, recCross.Body.String())
	}

	// 3. 默认严格模式拒绝 Anthropic beta 与 Responses 兼容字段
	anthReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"cn-model","max_tokens":32,"metadata":{"user_id":"x"},"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}],"tools":[{"name":"fn","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"fn"}}`))
		r.Header.Set("x-api-key", cnKey)
		r.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
		return r
	}
	recStrict := httptest.NewRecorder()
	handler.ServeHTTP(recStrict, anthReq())
	if recStrict.Code != http.StatusBadRequest {
		t.Fatalf("strict /v1/messages should return 400, got %d", recStrict.Code)
	}

	// 4. 开启兼容模式、思考透传和强制工具降级后，双协议均成功返回思考内容
	if _, err := gw.ChangeSettings(t.Context(), func(s *store.Settings) {
		s.ProtocolCompatMode = true
		s.ProtocolReasoningPassthrough = true
		s.DowngradeForcedToolChoice = true
	}); err != nil {
		t.Fatal(err)
	}
	recCompatAnth := httptest.NewRecorder()
	handler.ServeHTTP(recCompatAnth, anthReq())
	if recCompatAnth.Code != http.StatusOK || !strings.Contains(recCompatAnth.Body.String(), `"type":"thinking"`) || !strings.Contains(recCompatAnth.Body.String(), `"cn-ok"`) || seenToolChoice != "required" {
		t.Fatalf("compat /v1/messages failed: code=%d tool_choice=%q body=%s", recCompatAnth.Code, seenToolChoice, recCompatAnth.Body.String())
	}

	// 危险 beta 在兼容模式下仍被拒绝
	badBeta := anthReq()
	badBeta.Header.Set("anthropic-beta", "computer-use-2025-01-24")
	recBadBeta := httptest.NewRecorder()
	handler.ServeHTTP(recBadBeta, badBeta)
	if recBadBeta.Code != http.StatusBadRequest {
		t.Fatalf("computer-use beta should still return 400, got %d", recBadBeta.Code)
	}

	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"intl-model","temperature":0.2,"metadata":{"app":"codex"},"prompt_cache_key":"k","reasoning":{"effort":"high","summary":"auto"},"input":"hi","tools":[{"type":"function","name":"fn","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"fn"}}`))
	respReq.Header.Set("Authorization", "Bearer "+paidKey)
	recCompatResp := httptest.NewRecorder()
	handler.ServeHTTP(recCompatResp, respReq)
	if recCompatResp.Code != http.StatusOK || !strings.Contains(recCompatResp.Body.String(), `"type":"reasoning"`) || !strings.Contains(recCompatResp.Body.String(), `"intl-plan"`) || !strings.Contains(recCompatResp.Body.String(), `"intl-ok"`) {
		t.Fatalf("compat /v1/responses failed: code=%d body=%s", recCompatResp.Code, recCompatResp.Body.String())
	}
}

func TestHealthAndAdminMetricsExposeAccountSummaryAndLogDropped(t *testing.T) {
	db := testStore(t)
	ctx := t.Context()
	for _, acc := range []credential.Credential{
		{ID: "cn:active", Region: "cn", UID: "a", AccessToken: "tok-a", Enabled: true},
		{ID: "cn:exhausted", Region: "cn", UID: "e", AccessToken: "tok-e", Enabled: true},
		{ID: "cn:cooling", Region: "cn", UID: "c", AccessToken: "tok-c", Enabled: true},
		{ID: "cn:invalid", Region: "cn", UID: "i", AccessToken: "tok-i", Enabled: true},
		{ID: "cn:disabled", Region: "cn", UID: "d", AccessToken: "tok-d", Enabled: false},
	} {
		if err := db.SaveAccount(acc); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.SetAccountHealth(ctx, "cn:exhausted", "Exhausted", "upstream_quota_exhausted", time.Time{})
	_ = db.SetAccountHealth(ctx, "cn:cooling", "RateLimited", "upstream_rate_limited", time.Now().Add(time.Minute))
	_ = db.SetAccountHealth(ctx, "cn:invalid", "Invalid", "upstream_unauthorized", time.Time{})

	client := provider.New(time.Second)
	gw := gate.New(db, client, nil)
	auth := adminauth.NewWithOptions(db, "", false, false)
	service := &Server{
		Store:      db,
		Gateway:    gw,
		Provider:   client,
		Auth:       auth,
		Version:    "1.2.0",
		LogDropped: func() uint64 { return 7 },
	}
	handler := service.ManagementHandler()

	for _, path := range []string{"/health", "/admin/api/metrics"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		checks := map[string]float64{
			"account_count":      5,
			"accounts_active":    1,
			"accounts_exhausted": 1,
			"accounts_cooling":   1,
			"accounts_invalid":   1,
			"accounts_disabled":  1,
			"in_flight":          0,
			"log_dropped":        7,
		}
		for field, want := range checks {
			if payload[field] != want {
				t.Fatalf("%s field %s = %#v, want %v (body=%s)", path, field, payload[field], want, rec.Body.String())
			}
		}
	}
}
