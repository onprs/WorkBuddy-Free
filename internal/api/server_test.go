package api

import (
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
