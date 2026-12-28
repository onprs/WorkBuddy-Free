package gate

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func TestMapProviderErrorIdentifiesChannelVerificationAndLimits(t *testing.T) {
	got := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11128, Message: "request illegal"})
	if got.Status != http.StatusBadGateway || got.Type != "server_error" || got.Code != "upstream_channel_verification" {
		t.Fatalf("mapped channel verification error = %#v", got)
	}
	if strings.Contains(strings.ToLower(got.Message), "format") {
		t.Fatalf("channel verification was mislabeled as a format error: %q", got.Message)
	}
	ctxErr := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11115, Message: "prompt is too long"})
	if ctxErr.Status != http.StatusBadRequest || ctxErr.Code != "context_length_exceeded" {
		t.Fatalf("mapped context length error = %#v", ctxErr)
	}
	planErr := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11158, Message: "model [gpt-6.3-astra] is not allowed for user type [personal_free_user]"})
	if planErr.Status != http.StatusBadRequest || planErr.Type != "invalid_request_error" || planErr.Code != "upstream_model_not_in_plan" {
		t.Fatalf("mapped plan restriction error = %#v", planErr)
	}
	offlineErr := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11166, Message: "model [gemini-4-argon] is offline"})
	if offlineErr.Status != http.StatusBadRequest || offlineErr.Type != "invalid_request_error" || offlineErr.Code != "upstream_model_offline" {
		t.Fatalf("mapped offline model error = %#v", offlineErr)
	}
	imgErr := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusBadRequest, Code: 11135, Message: "invalid image data"})
	if imgErr.Status != http.StatusBadRequest || imgErr.Type != "invalid_request_error" || imgErr.Code != "invalid_image_data" {
		t.Fatalf("mapped image error = %#v", imgErr)
	}
	restricted := mapProviderError(&provider.UpstreamError{StatusCode: http.StatusForbidden, Code: 11140, Message: "request illegal"})
	if restricted.Status != http.StatusBadGateway || restricted.Code != "upstream_account_restricted" {
		t.Fatalf("mapped restricted error = %#v", restricted)
	}
}

func TestObserveFailureMarksAccountRestrictedOn11140AndCatalogMaxTokensForwarded(t *testing.T) {
	var seenMaxTokens int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"m","maxOutputTokens":32768}]}}`)
		case "/v2/chat/completions":
			var body struct {
				MaxTokens int64 `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenMaxTokens = body.MaxTokens
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"code":11140,"msg":"request illegal"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db, err := store.Open(t.TempDir()+"/test.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	account := credential.Credential{ID: "intl:restricted", Region: "intl", UID: "u", AccessToken: "tok", Enabled: true}
	if err := db.SaveAccount(account); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	gateway := New(db, client, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	response := httptest.NewRecorder()
	gateway.Chat(response, request, "req-id", "key-id", []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if seenMaxTokens != 32768 {
		t.Fatalf("catalog maxOutputTokens not forwarded: got %d", seenMaxTokens)
	}
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", response.Code)
	}
	states, err := db.AccountStates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if states[account.ID].Status != "Invalid" || states[account.ID].LastError != "upstream_account_restricted" {
		t.Fatalf("account state = %#v", states[account.ID])
	}
}

func TestUpstreamFailureDiagnosticsAreRedacted(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"m"}]}}`)
		case "/v2/chat/completions":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11101,"msg":"not available","data":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db, err := store.Open(t.TempDir()+"/test.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secret, prompt := "private-access-token", "user prompt that must not enter logs"
	account := credential.Credential{ID: "intl:test", Region: "intl", UID: "test", AccessToken: secret, Enabled: true}
	if err := db.SaveAccount(account); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	var logs bytes.Buffer
	gateway := New(db, client, slog.New(slog.NewJSONHandler(&logs, nil)))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"`+prompt+`"}]}`))
	response := httptest.NewRecorder()
	gateway.Chat(response, request, "req-id", "key-id", []byte(`{"model":"m","messages":[{"role":"user","content":"`+prompt+`"}]}`))
	text := logs.String()
	if !strings.Contains(text, "upstream_status") || !strings.Contains(text, "upstream_code") || !strings.Contains(text, "11101") || strings.Contains(text, secret) || strings.Contains(text, prompt) {
		t.Fatalf("diagnostics were missing or leaked content: %s", text)
	}
}
