package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestChatForcesUpstreamSSEAndKeepsMessages(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/chat/completions" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if string(body["stream"]) != "true" || !strings.Contains(string(body["messages"]), "hello") || !strings.Contains(string(body["stream_options"]), "include_usage") {
			t.Fatalf("unexpected body: %s", mustMarshal(body))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()
	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	resp, err := client.Chat(context.Background(), credential.Credential{Region: "cn", AccessToken: "secret"}, []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":false}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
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
