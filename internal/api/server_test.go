package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func TestAdminAndModelAPIAuthenticationAndChatFlow(t *testing.T) {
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
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-test\",\"model\":\"mock-model\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	gateway := gate.New(db, client, logger)
	service := &Server{Store: db, Gateway: gateway, Provider: client, AdminKey: "this-is-a-long-admin-secret-value"}
	management := httptest.NewServer(service.ManagementHandler())
	defer management.Close()
	models := httptest.NewServer(service.APIHandler())
	defer models.Close()

	adminRequest := func(method, path, body string, admin string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(method, management.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+admin)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := adminRequest(http.MethodPost, "/admin/api/accounts/import", `{"region":"cn","credential":{"accessToken":"access-secret-123456","refreshToken":"refresh-secret-123456","uid":"test-user"}}`, service.AdminKey)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("import status = %d", response.StatusCode)
	}
	_ = response.Body.Close()
	response = adminRequest(http.MethodGet, "/admin/api/accounts", "", service.AdminKey)
	accountList, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || strings.Contains(string(accountList), "access-secret-123456") || strings.Contains(string(accountList), "refresh-secret-123456") {
		t.Fatalf("account list exposed credential material: %s, %v", accountList, err)
	}
	response = adminRequest(http.MethodPost, "/admin/api/keys", `{"note":"integration"}`, service.AdminKey)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("key status = %d", response.StatusCode)
	}
	var keyResponse struct {
		Key  string `json:"key"`
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
	}
	if err := json.NewDecoder(response.Body).Decode(&keyResponse); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if keyResponse.Key == "" {
		t.Fatal("API key was not returned at creation")
	}

	unauthorized, err := http.Get(models.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.StatusCode)
	}
	_ = unauthorized.Body.Close()
	request, _ := http.NewRequest(http.MethodGet, management.URL+"/admin/api/accounts", nil)
	request.Header.Set("Authorization", "Bearer "+keyResponse.Key)
	wrongCredential, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if wrongCredential.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API key authenticated admin: %d", wrongCredential.StatusCode)
	}
	_ = wrongCredential.Body.Close()

	request, _ = http.NewRequest(http.MethodGet, models.URL+"/v1/models", nil)
	request.Header.Set("Authorization", "Bearer "+keyResponse.Key)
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
		t.Fatalf("catalog = %#v status %d", catalogBody, catalog.StatusCode)
	}

	request, _ = http.NewRequest(http.MethodPost, models.URL+"/v1/chat/completions", strings.NewReader(`{"model":"mock-model","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	request.Header.Set("Authorization", "Bearer "+keyResponse.Key)
	request.Header.Set("Content-Type", "application/json")
	completion, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.NewDecoder(completion.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	_ = completion.Body.Close()
	if completion.StatusCode != http.StatusOK || chats.Load() != 1 {
		t.Fatalf("completion status=%d chats=%d", completion.StatusCode, chats.Load())
	}
	choices := result["choices"].([]any)
	message := choices[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "hello" || result["usage"].(map[string]any)["total_tokens"].(float64) != 3 {
		t.Fatalf("unexpected completion: %#v", result)
	}
}

func TestUnsupportedProtocolsAndEmptyAccountStateAreExplicit(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	meta, key, err := db.CreateAPIKey("test")
	if err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	service := &Server{Store: db, Gateway: gate.New(db, client, nil), Provider: client, AdminKey: "this-is-a-long-admin-secret-value"}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("Responses status = %d", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer "+key)
	recorder = httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "no_available_account") {
		t.Fatalf("empty account response = %d %s", recorder.Code, recorder.Body.String())
	}
	if err := db.SetAPIKeyEnabled(meta.ID, false); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("x-api-key", key)
	recorder = httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("disabled API key status = %d", recorder.Code)
	}
}

func TestChatRefreshes401BeforeStartingDownstreamStream(t *testing.T) {
	var chatCalls, refreshCalls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/chat/completions":
			if chatCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer new-access-token" {
				t.Errorf("retry used old credential")
			}
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl-refresh","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n"+`data: [DONE]`+"\n\n")
		case "/v2/plugin/auth/token/refresh":
			refreshCalls.Add(1)
			if r.Header.Get("X-Refresh-Token") != "old-refresh-token" {
				t.Errorf("refresh token missing")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"new-access-token","refreshToken":"new-refresh-token","expiresIn":600}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "cn:user", Region: "cn", UID: "user", AccessToken: "old-access-token", RefreshToken: "old-refresh-token", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	_, key, err := db.CreateAPIKey("refresh-test")
	if err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	service := &Server{Store: db, Gateway: gate.New(db, client, nil), Provider: client}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mock","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	request.Header.Set("Authorization", "Bearer "+key)
	recorder := httptest.NewRecorder()
	service.APIHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || chatCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("status=%d chats=%d refreshes=%d body=%s", recorder.Code, chatCalls.Load(), refreshCalls.Load(), recorder.Body.String())
	}
	accounts, err := db.ListAccounts()
	if err != nil || accounts[0].AccessToken != "new-access-token" || accounts[0].RefreshToken != "new-refresh-token" {
		t.Fatalf("credential was not updated: %#v, %v", accounts, err)
	}
}

func TestChatRejectsNonBooleanStreamBeforeUpstream(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, key, err := db.CreateAPIKey("invalid-stream")
	if err != nil {
		t.Fatal(err)
	}
	service := &Server{Store: db, Gateway: gate.New(db, provider.New(time.Second), nil)}
	for _, value := range []string{`"true"`, "null", "1"} {
		body := `{"model":"m","messages":[{"role":"user","content":"hello"}],"stream":` + value + `}`
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		service.APIHandler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("stream %s returned %d: %s", value, recorder.Code, recorder.Body.String())
		}
	}
}

func TestImportKeepsSuccessfulBatchRows(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service := &Server{Store: db, Gateway: gate.New(db, provider.New(time.Second), nil), Provider: provider.New(time.Second), AdminKey: "this-is-a-long-admin-secret-value"}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/import", strings.NewReader(`{"region":"cn","credential":[{"uid":"one","accessToken":"access-token-one-123456"},{"uid":"two","refreshToken":"refresh-only"}]}`))
	request.Header.Set("Authorization", "Bearer "+service.AdminKey)
	recorder := httptest.NewRecorder()
	service.ManagementHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"succeeded":1`) || !strings.Contains(recorder.Body.String(), `"failed":1`) {
		t.Fatalf("batch result = %d %s", recorder.Code, recorder.Body.String())
	}
	accounts, err := db.ListAccounts()
	if err != nil || len(accounts) != 1 || accounts[0].UID != "one" {
		t.Fatalf("accounts = %#v, %v", accounts, err)
	}
}
