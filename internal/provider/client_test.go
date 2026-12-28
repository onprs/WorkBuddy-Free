package provider

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/onprs/workbuddy-free/internal/credential"
)

func TestModelsRejectFailedCatalogInsteadOfStaticFallback(t *testing.T) {
	if _, err := parseModels([]byte(`{"code":0,"data":{"models":[]}}`)); err == nil {
		t.Fatal("empty model catalog accepted")
	}
	if _, err := parseModels([]byte(`{"code":42,"msg":"error","data":{}}`)); err == nil {
		t.Fatal("failed envelope accepted")
	}
}

func TestModelsReadDynamicCatalogAndDeduplicate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/config" || r.Header.Get("Authorization") != "Bearer access" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("User-Agent") != userAgentCN || r.Header.Get("X-Client-Platform") != "linux" || r.Header.Get("X-Client-Product") != "CodeBuddy" || r.Header.Get("X-Product") != "SaaS" || r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
			t.Fatalf("required catalog headers are missing")
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["model-a"]}],"models":[{"id":"model-a","name":"A","maxInputTokens":99},{"id":"model-a"},{"id":"model-ui"},{"id":"model-b"}]}}`))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	models, err := client.Models(context.Background(), credential.Credential{Region: "cn", AccessToken: "access"})
	if err != nil || len(models) != 1 || models[0].ID != "model-a" || models[0].MaxInputTokens != 99 {
		t.Fatalf("models = %#v, %v", models, err)
	}
}

func TestModelsKeepCatalogWhenNoCLIAgentIsPresent(t *testing.T) {
	models, err := parseModels([]byte(`{"code":0,"data":{"agents":[{"name":"ide","models":["model-ui"]}],"models":[{"id":"model-ui"}]}}`))
	if err != nil || len(models) != 1 || models[0].ID != "model-ui" {
		t.Fatalf("models=%#v err=%v", models, err)
	}
}

func TestModelsFallsBackToPersonalCatalog(t *testing.T) {
	var paths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if len(paths) == 1 {
			_, _ = w.Write([]byte(`{"code":12403,"msg":"not available","data":{}}`))
			return
		}
		if r.URL.Path != "/v2/enterprises/personal/models" || r.Header.Get("X-Client-ID") != "codebuddy-cli" {
			t.Errorf("unexpected fallback request %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"models":[{"id":"personal-model"}]}}`))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	models, err := client.Models(context.Background(), credential.Credential{Region: "cn", AccessToken: "access"})
	if err != nil || len(models) != 1 || models[0].ID != "personal-model" || len(paths) != 2 {
		t.Fatalf("models=%#v paths=%v err=%v", models, paths, err)
	}
}

func TestNormalizeToolChoiceRejectsForcedFunctionObject(t *testing.T) {
	if _, err := normalizeToolChoice(json.RawMessage(`{"type":"function","function":{"name":"echo_value"}}`)); err == nil {
		t.Fatal("forced function tool choice accepted")
	}
	value, err := normalizeToolChoice(json.RawMessage(`{"type":"auto"}`))
	if err != nil || string(value) != `"auto"` {
		t.Fatalf("auto tool choice = %s, %v", value, err)
	}
}

func TestChatForcesUpstreamSSEAndAlignsCNCLIProtocol(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("CN Chat Content-Encoding = %q, want gzip", r.Header.Get("Content-Encoding"))
		}
		if r.Header.Get("User-Agent") != userAgentCN ||
			r.Header.Get("X-Requested-With") != "XMLHttpRequest" ||
			r.Header.Get("X-Client-Version") != cnCLIVersion ||
			r.Header.Get("X-Client-Platform") != "linux" ||
			r.Header.Get("X-Client-Product") != "CodeBuddy" ||
			r.Header.Get("X-IDE-Type") != "CLI" ||
			r.Header.Get("X-IDE-Name") != "CLI" ||
			r.Header.Get("X-IDE-Version") != cnCLIVersion ||
			r.Header.Get("X-Codebuddy-Request") != "1" ||
			r.Header.Get("X-Agent-Intent") != "craft" ||
			r.Header.Get("X-Agent-Purpose") != "conversation" ||
			r.Header.Get("X-Product") != "SaaS" ||
			r.Header.Get("x-stainless-os") != "Linux" {
			t.Fatalf("CN CLI headers incomplete: %#v", r.Header)
		}
		for _, forbidden := range []string{"Origin", "Referer", "X-Client-ID", "X-Refresh-Token", "X-Device-Token", "X-No-User-Id", "X-No-Enterprise-Id", "X-No-Department-Info"} {
			if r.Header.Get(forbidden) != "" {
				t.Fatalf("CN CLI request unexpectedly sent %s=%q", forbidden, r.Header.Get(forbidden))
			}
		}
		if r.Header.Get("X-Request-ID") == "" || r.Header.Get("X-Request-ID") != r.Header.Get("X-Conversation-Message-ID") {
			t.Fatalf("request/message ID mismatch: %q vs %q", r.Header.Get("X-Request-ID"), r.Header.Get("X-Conversation-Message-ID"))
		}
		if r.Header.Get("X-Root-Request-ID") == "" || r.Header.Get("X-Root-Request-ID") != r.Header.Get("X-Conversation-Request-ID") {
			t.Fatalf("root/conversation request ID mismatch: %q vs %q", r.Header.Get("X-Root-Request-ID"), r.Header.Get("X-Conversation-Request-ID"))
		}
		if !strings.HasPrefix(r.Header.Get("traceparent"), "00-"+r.Header.Get("X-Trace-ID")+"-") {
			t.Fatalf("invalid traceparent: %q (trace=%q)", r.Header.Get("traceparent"), r.Header.Get("X-Trace-ID"))
		}
		if r.Header.Get("X-Enterprise-Id") != "ent-1" || r.Header.Get("X-Tenant-Id") != "ent-1" {
			t.Fatalf("enterprise/tenant headers mismatch: %q / %q", r.Header.Get("X-Enterprise-Id"), r.Header.Get("X-Tenant-Id"))
		}
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		var body struct {
			Stream        bool `json:"stream"`
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(gz).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if !body.Stream || !body.StreamOptions.IncludeUsage || len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Role != "user" || body.Messages[1].Content != "hello" {
			t.Fatalf("unexpected normalized body: %+v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	resp, err := client.Chat(context.Background(), credential.Credential{ID: "cn:u1", Region: "cn", UID: "u1", EnterpriseID: "ent-1", AccessToken: "secret", RefreshToken: "must-not-leak", DeviceToken: "must-not-send"}, []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":false}`), ChatOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestChatAddsStableInternationalConversationAndCLIHeaders(t *testing.T) {
	var requests []http.Header
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Content-Encoding") != "" {
			t.Fatalf("intl request unexpectedly compressed: %q", r.Header.Get("Content-Encoding"))
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || len(body.Messages) < 2 || body.Messages[0].Role != "system" {
			t.Fatalf("intl request missing leading system message: %s", raw)
		}
		requests = append(requests, r.Header.Clone())
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	account := credential.Credential{ID: "intl:test-account", Region: "intl", AccessToken: "secret", RefreshToken: "must-not-leak"}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":false}`)
	for range 2 {
		resp, err := client.Chat(context.Background(), account, body, ChatOptions{SessionID: "stable-session"})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	first := requests[0]
	if first.Get("User-Agent") != userAgentIntlCLI || first.Get("X-Client-ID") != "codebuddy-cli" || first.Get("X-Client-Version") != intlCLIVersion || first.Get("X-Requested-With") != "XMLHttpRequest" || first.Get("Origin") != server.URL || first.Get("Referer") != server.URL+"/" {
		t.Fatalf("intl CLI headers mismatch: %#v", first)
	}
	if first.Get("X-Refresh-Token") != "" || first.Get("X-No-User-Id") != "1" || first.Get("X-No-Enterprise-Id") != "1" || first.Get("X-No-Department-Info") != "1" {
		t.Fatalf("intl account fallback headers mismatch: %#v", first)
	}
	if first.Get("X-Device-Token") != "" {
		t.Fatalf("intl request without device token unexpectedly sent it: %q", first.Get("X-Device-Token"))
	}
	conversationID := first.Get("X-Conversation-ID")
	if conversationID == "" || conversationID != requests[1].Get("X-Conversation-ID") {
		t.Fatalf("conversation IDs are missing or unstable: %q, %q", conversationID, requests[1].Get("X-Conversation-ID"))
	}
	for _, name := range []string{"X-Conversation-ID", "X-Conversation-Request-ID", "X-Conversation-Message-ID", "X-Request-ID", "X-Root-Request-ID", "X-Trace-ID"} {
		for _, headers := range requests {
			if _, err := uuid.Parse(headers.Get(name)); err != nil {
				t.Fatalf("%s is not a UUID: %q", name, headers.Get(name))
			}
		}
	}
	for _, name := range []string{"X-Conversation-Request-ID", "X-Conversation-Message-ID", "X-Request-ID"} {
		if requests[0].Get(name) == requests[1].Get(name) {
			t.Fatalf("%s was reused across requests", name)
		}
	}
	if len(first.Get("X-Conversation-Message-ID")) != 32 || strings.Contains(first.Get("X-Conversation-Message-ID"), "-") {
		t.Fatalf("X-Conversation-Message-ID must be 32-char hyphenless UUID: %q", first.Get("X-Conversation-Message-ID"))
	}
}

func TestChatSendsOptionalInternationalDeviceToken(t *testing.T) {
	var headers []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("X-Device-Token"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	account := credential.Credential{ID: "intl:token-account", Region: "intl", UID: "token-user", AccessToken: "secret", DeviceToken: "v3:account-token"}
	for range 2 {
		resp, err := client.Chat(context.Background(), account, []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":false}`), ChatOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if len(headers) != 2 || headers[0] != "v3:account-token" || headers[1] != "v3:account-token" {
		t.Fatalf("device token headers = %#v", headers)
	}
}

func TestIntlDeviceTokenSourcesPriorityAndRotation(t *testing.T) {
	dir := t.TempDir()
	single := filepath.Join(dir, "token.txt")
	if err := os.WriteFile(single, []byte("v3:file-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := New(time.Second)
	account := credential.Credential{ID: "intl:u1", Region: "intl", UID: "u1", DeviceToken: "v3:account-token"}

	client.IntlDeviceTokenFile = single
	if got, err := client.intlDeviceToken(account); err != nil || got != "v3:file-token" {
		t.Fatalf("file token = %q, %v", got, err)
	}
	if err := os.WriteFile(single, []byte("v3:rotated-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := client.intlDeviceToken(account); err != nil || got != "v3:rotated-token" {
		t.Fatalf("rotated file token = %q, %v", got, err)
	}

	client.IntlDeviceToken = "v3:env-token"
	if got, err := client.intlDeviceToken(account); err != nil || got != "v3:env-token" {
		t.Fatalf("environment token did not override file: %q, %v", got, err)
	}
	client.IntlDeviceToken = ""

	tokens := filepath.Join(dir, "tokens")
	if err := os.MkdirAll(tokens, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokens, "u1.txt"), []byte("v3:u1-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokens, "u2"), []byte("v3:u2-token"), 0600); err != nil {
		t.Fatal(err)
	}
	client.IntlDeviceTokenFile = tokens
	if got, err := client.intlDeviceToken(account); err != nil || got != "v3:u1-token" {
		t.Fatalf("uid .txt token = %q, %v", got, err)
	}
	other := account
	other.UID = "u2"
	if got, err := client.intlDeviceToken(other); err != nil || got != "v3:u2-token" {
		t.Fatalf("uid plain token = %q, %v", got, err)
	}
	missing := account
	missing.UID = "u3"
	if got, err := client.intlDeviceToken(missing); err != nil || got != "v3:account-token" {
		t.Fatalf("missing uid leaked another account token or skipped credential fallback: %q, %v", got, err)
	}
	noToken := missing
	noToken.DeviceToken = ""
	if got, err := client.intlDeviceToken(noToken); err != nil || got != "" {
		t.Fatalf("missing token should be omitted: %q, %v", got, err)
	}

	client.IntlDeviceTokenFile = filepath.Join(dir, "missing.txt")
	if got, err := client.intlDeviceToken(account); err != nil || got != "v3:account-token" {
		t.Fatalf("missing file fallback = %q, %v", got, err)
	}

	bad := filepath.Join(dir, "bad.txt")
	if err := os.WriteFile(bad, []byte("v3:bad\ntoken"), 0600); err != nil {
		t.Fatal(err)
	}
	client.IntlDeviceTokenFile = bad
	if _, err := client.intlDeviceToken(account); err == nil {
		t.Fatal("invalid multi-line device token was accepted")
	}

	cn := account
	cn.Region = "cn"
	client.IntlDeviceToken = "v3:env-token"
	client.IntlDeviceTokenFile = ""
	if got, err := client.intlDeviceToken(cn); err != nil || got != "" {
		t.Fatalf("CN account unexpectedly resolved intl device token: %q, %v", got, err)
	}
}

func TestPrepareChatRequestBodyNormalization(t *testing.T) {
	t.Run("developer role promoted and leading systems merged", func(t *testing.T) {
		raw := []byte(`{
			"model": "m",
			"stream": false,
			"stream_options": null,
			"temperature": null,
			"max_tokens": null,
			"max_completion_tokens": 2048,
			"reasoning_effort": "off",
			"reasoning_summary": "auto",
			"tools": [],
			"tool_choice": "auto",
			"parallel_tool_calls": true,
			"messages": [
				{"role": "developer", "content": [{"type": "text", "text": "rule-1"}]},
				{"role": "system", "content": "rule-2"},
				{"role": "user", "content": [{"type": "text", "text": "hi"}, {"type": "text", "text": "!"}]},
				{"role": "assistant", "content": null, "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "a", "arguments": "{}"}}]},
				{"role": "assistant", "content": "", "tool_calls": [{"id": "c2", "type": "function", "function": {"name": "b", "arguments": "{}"}}]},
				{"role": "tool", "tool_call_id": "c1", "content": [{"type": "text", "text": "ok1"}]},
				{"role": "tool", "tool_call_id": "c2", "content": null}
			]
		}`)
		got, err := prepareChatRequestBody(raw, 4096)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatal(err)
		}
		if out["stream"] != true || out["max_tokens"] != float64(2048) {
			t.Fatalf("stream/max_tokens mismatch: %s", got)
		}
		for _, dropped := range []string{"max_completion_tokens", "temperature", "reasoning_effort", "reasoning_summary", "tools", "tool_choice", "parallel_tool_calls"} {
			if _, exists := out[dropped]; exists {
				t.Fatalf("field %s should have been dropped: %s", dropped, got)
			}
		}
		streamOpts := out["stream_options"].(map[string]any)
		if streamOpts["include_usage"] != true {
			t.Fatalf("stream_options = %#v", streamOpts)
		}
		msgs := out["messages"].([]any)
		if len(msgs) != 5 {
			t.Fatalf("messages len = %d, want 5: %s", len(msgs), got)
		}
		first := msgs[0].(map[string]any)
		if first["role"] != "system" || first["content"] != "rule-1\n\nrule-2" {
			t.Fatalf("first message = %#v", first)
		}
		user := msgs[1].(map[string]any)
		if user["content"] != "hi!" {
			t.Fatalf("user content = %#v", user["content"])
		}
		assistant := msgs[2].(map[string]any)
		calls := assistant["tool_calls"].([]any)
		if assistant["content"] != "" || len(calls) != 2 {
			t.Fatalf("merged assistant = %#v", assistant)
		}
		if msgs[3].(map[string]any)["content"] != "ok1" || msgs[4].(map[string]any)["content"] != "" {
			t.Fatalf("tool messages = %#v %#v", msgs[3], msgs[4])
		}
	})

	t.Run("later system message promoted without losing order", func(t *testing.T) {
		raw := []byte(`{"model":"m","messages":[{"role":"user","content":"u1"},{"role":"developer","content":"sys"}]}`)
		got, err := prepareChatRequestBody(raw, 8192)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			MaxTokens int `json:"max_tokens"`
			Messages  []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatal(err)
		}
		if out.MaxTokens != 8192 || len(out.Messages) != 2 || out.Messages[0].Role != "system" || out.Messages[0].Content != "sys" || out.Messages[1].Role != "user" {
			t.Fatalf("unexpected promoted output: %+v", out)
		}
	})

	t.Run("null tool_choice dropped and explicit stream_options false preserved", func(t *testing.T) {
		raw := []byte(`{
			"model": "m",
			"stream_options": {"include_usage": false},
			"reasoning_effort": "high",
			"tools": [{"type": "function", "function": {"name": "ping", "parameters": {"type": "object"}}}],
			"tool_choice": null,
			"messages": [{"role": "user", "content": "hi"}]
		}`)
		got, err := prepareChatRequestBody(raw, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatal(err)
		}
		if _, exists := out["tool_choice"]; exists {
			t.Fatalf("null tool_choice was not dropped: %s", got)
		}
		if _, exists := out["max_tokens"]; exists {
			t.Fatalf("max_tokens invented without catalog limit: %s", got)
		}
		if out["reasoning_effort"] != "high" {
			t.Fatalf("explicit reasoning_effort lost: %s", got)
		}
		if out["stream_options"].(map[string]any)["include_usage"] != false {
			t.Fatalf("explicit stream_options.include_usage=false was overwritten: %s", got)
		}
	})
}

func TestReadUpstreamErrorBodyParsesStringAndNumericCodes(t *testing.T) {
	for _, payload := range []string{
		`{"code":11128,"msg":"request illegal"}`,
		`{"code":"11128","msg":"request illegal"}`,
		`{"error":{"code":"11115","message":"prompt too long"}}`,
	} {
		resp := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(payload)),
		}
		err := readUpstreamError(resp)
		upstream, ok := err.(*UpstreamError)
		if !ok || (upstream.Code != 11128 && upstream.Code != 11115) {
			t.Fatalf("payload=%s parsed=%#v", payload, err)
		}
	}
}

func TestChatGeneratesFreshConversationWithoutSession(t *testing.T) {
	first, err := conversationHeaders("intl:test-account", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := conversationHeaders("intl:test-account", "")
	if err != nil {
		t.Fatal(err)
	}
	firstID, secondID := first.Get("X-Conversation-ID"), second.Get("X-Conversation-ID")
	if firstID == "" || firstID == secondID {
		t.Fatalf("conversation IDs were not generated independently: %q, %q", firstID, secondID)
	}
	for _, id := range []string{firstID, secondID} {
		if _, err := uuid.Parse(id); err != nil {
			t.Fatalf("conversation ID is not a UUID: %q", id)
		}
	}
}

func TestOAuthStartAndPendingPoll(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			if r.Method != http.MethodPost {
				t.Errorf("method = %s", r.Method)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"opaque","authUrl":"https://login.example.test/authorize"}}`))
		case "/v2/plugin/auth/token":
			_, _ = w.Write([]byte(`{"code":11217,"msg":"pending"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	login, err := client.StartLogin(context.Background(), "cn")
	if err != nil || login.ID == "" || login.AuthURL == "" {
		t.Fatalf("login = %#v, %v", login, err)
	}
	account, pending, err := client.PollLogin(context.Background(), login.ID)
	if account != nil || !pending || err != nil {
		t.Fatalf("poll = %#v, %v, %v", account, pending, err)
	}
}

func TestOAuthSuccessfulPollKeepsCookieAndNormalizesCredential(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			http.SetCookie(w, &http.Cookie{Name: "login", Value: "session", Path: "/"})
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"state-1","authUrl":"https://login.example.test/authorize"}}`))
		case "/v2/plugin/auth/token":
			if cookie, err := r.Cookie("login"); err != nil || cookie.Value != "session" {
				t.Errorf("OAuth cookie not preserved: %v", err)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"access-123456789","refreshToken":"refresh-123456789","expiresIn":300,"domain":"www.codebuddy.cn"}}`))
		case "/v2/plugin/login/account":
			if r.Header.Get("Authorization") != "Bearer access-123456789" {
				t.Errorf("account lookup authorization missing")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"uid":"oauth-user","nickname":"Authorized"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	login, err := client.StartLogin(context.Background(), "cn")
	if err != nil {
		t.Fatal(err)
	}
	account, pending, err := client.PollLogin(context.Background(), login.ID)
	if err != nil || pending || account == nil {
		t.Fatalf("poll=%#v pending=%v err=%v", account, pending, err)
	}
	if account.ID != "cn:oauth-user" || account.AccessToken != "access-123456789" || account.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("unexpected credential %#v", account)
	}
	if _, pending, err := client.PollLogin(context.Background(), login.ID); err == nil || pending {
		t.Fatal("completed OAuth session was reusable")
	}
}

func TestRefreshRotatesToken(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Refresh-Token") != "refresh-old" {
			t.Fatalf("refresh token not sent: %q", r.Header.Get("X-Refresh-Token"))
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"new-access","refreshToken":"new-refresh","expiresIn":120}}`))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	old := credential.Credential{Region: "cn", UID: "u", AccessToken: "old", RefreshToken: "refresh-old"}
	updated, err := client.Refresh(context.Background(), old)
	if err != nil || updated.AccessToken != "new-access" || updated.RefreshToken != "new-refresh" || updated.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("refresh = %#v, %v", updated, err)
	}
}

func mustMarshal(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func makeTestJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadRaw, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadRaw)
	return header + "." + payload + ".sig"
}

func TestOAuthPollFallsBackToJWTWhenLoginAccountReturns12151(t *testing.T) {
	jwtToken := makeTestJWT(map[string]any{
		"sub":      "qq-user-1001",
		"nickname": "QQTester",
		"iss":      "https://www.codebuddy.cn/auth/realms/copilot",
		"exp":      time.Now().Add(time.Hour).Unix(),
	})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"state-qq","authUrl":"https://copilot.tencent.com/login?platform=CLI&state=state-qq"}}`))
		case "/v2/plugin/auth/token":
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"` + jwtToken + `","refreshToken":"rt-qq","expiresIn":600,"domain":"www.codebuddy.cn"}}`))
		case "/v2/plugin/login/account":
			_, _ = w.Write([]byte(`{"code":12151,"msg":"12151:not choose login account"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL

	login, err := client.StartLoginWithOptions(context.Background(), "cn", LoginOptions{ForceLogin: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(login.AuthURL, "force_login=true") {
		t.Fatalf("AuthURL missing force_login=true: %s", login.AuthURL)
	}
	account, pending, err := client.PollLogin(context.Background(), login.ID)
	if err != nil || pending || account == nil {
		t.Fatalf("poll=%#v pending=%v err=%v", account, pending, err)
	}
	if account.ID != "cn:qq-user-1001" || account.UID != "qq-user-1001" || account.Nickname != "QQTester" || account.Domain != "www.codebuddy.cn" || account.RefreshToken != "rt-qq" {
		t.Fatalf("unexpected fallback account %#v", account)
	}
}

func TestOAuthStageConfirmAndCancelLifecycle(t *testing.T) {
	tokenCalls := 0
	jwtToken := makeTestJWT(map[string]any{
		"sub":                "staged-user",
		"preferred_username": "StagedNick",
		"iss":                "https://www.workbuddy.ai/auth/realms/copilot",
		"exp":                time.Now().Add(time.Hour).Unix(),
	})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"state-stage","authUrl":"https://www.workbuddy.ai/login?platform=workbuddy-ai&state=state-stage"}}`))
		case "/v2/plugin/auth/token":
			tokenCalls++
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"` + jwtToken + `","refreshToken":"rt-stage","expiresIn":600,"domain":"www.workbuddy.ai"}}`))
		case "/v2/plugin/login/account":
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL

	login1, err := client.StartLogin(context.Background(), "intl")
	if err != nil {
		t.Fatal(err)
	}
	acct1, pending, err := client.StageLogin(context.Background(), login1.ID)
	if err != nil || pending || acct1 == nil || acct1.Nickname != "StagedNick" {
		t.Fatalf("first stage=%#v pending=%v err=%v", acct1, pending, err)
	}
	acct2, pending, err := client.StageLogin(context.Background(), login1.ID)
	if err != nil || pending || acct2 == nil || acct2.ID != acct1.ID {
		t.Fatalf("second stage=%#v pending=%v err=%v", acct2, pending, err)
	}
	if tokenCalls != 1 {
		t.Fatalf("expected cached stage result with 1 upstream token poll, got %d", tokenCalls)
	}
	peeked, err := client.PeekPendingLogin(login1.ID)
	if err != nil || peeked.ID != "intl:staged-user" {
		t.Fatalf("peek=%#v err=%v", peeked, err)
	}
	if !client.CancelLogin(login1.ID) {
		t.Fatal("CancelLogin returned false")
	}
	if _, err := client.PeekPendingLogin(login1.ID); err == nil {
		t.Fatal("canceled session should not stay peekable")
	}

	login2, err := client.StartLogin(context.Background(), "intl")
	if err != nil {
		t.Fatal(err)
	}
	if _, pending, err := client.StageLogin(context.Background(), login2.ID); err != nil || pending {
		t.Fatalf("stage2 pending=%v err=%v", pending, err)
	}
	client.CompleteLogin(login2.ID)
	if _, err := client.PeekPendingLogin(login2.ID); err == nil {
		t.Fatal("completed session remained peekable")
	}
}

func TestParseModelsCapabilitiesAndNormalizeImageAndForcedToolChoice(t *testing.T) {
	raw := []byte(`{"code":0,"data":{"models":[
		{"id":"vision-ok","supportsImages":true,"disabledMultimodal":false,"supportsReasoning":true,"supportsToolCall":true},
		{"id":"disabled-mm","supportsImages":true,"disabledMultimodal":true,"supportsReasoning":false,"supportsToolCall":true}
	]}}`)
	models, err := parseModels(raw)
	if err != nil || len(models) != 2 {
		t.Fatalf("parseModels = %#v err=%v", models, err)
	}
	if models[0].SupportsImages == nil || !*models[0].SupportsImages || models[0].SupportsReasoning == nil || !*models[0].SupportsReasoning {
		t.Fatalf("vision-ok capabilities = %#v", models[0])
	}
	if models[1].SupportsImages == nil || *models[1].SupportsImages {
		t.Fatalf("disabledMultimodal=true should yield supports_images=false: %#v", models[1])
	}

	reqBody := []byte(`{"model":"vision-ok","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"f"}}}`)
	if _, err := prepareChatRequestBodyWithOptions(reqBody, 0, false); err == nil {
		t.Fatal("strict forced tool_choice should fail")
	}
	prepared, err := prepareChatRequestBodyWithOptions(reqBody, 0, true)
	if err != nil {
		t.Fatalf("downgraded prepare failed: %v", err)
	}
	if !strings.Contains(string(prepared), `"tool_choice":"required"`) || !strings.Contains(string(prepared), `"image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}`) {
		t.Fatalf("unexpected prepared body: %s", prepared)
	}
}
