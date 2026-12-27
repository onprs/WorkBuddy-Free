package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

const maxImportBody = 16 << 20
const maxChatBody = 8 << 20

type Server struct {
	Store    *store.Store
	Gateway  *gate.Gateway
	Provider *provider.Client
	AdminKey string
	APIKey   string
	Version  string
}

func (s *Server) ManagementHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.Handle("/admin/api/", s.requireAdmin(http.HandlerFunc(s.adminRoute)))
	return s.requestIDs(mux)
}

func (s *Server) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/v1/", s.requireAPIKey(http.HandlerFunc(s.modelRoute)))
	return s.requestIDs(mux)
}

func (s *Server) requestIDs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := newRequestID()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "request_id_error", "request initialization failed")
			return
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(contextWithRequestID(r.Context(), id)))
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.Store.ListAccounts()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "storage_error", "storage is unavailable")
		return
	}
	version := s.Version
	if version == "" {
		version = "dev"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": version, "account_count": len(accounts)})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := bearer(r.Header.Get("Authorization"))
		if provided == "" {
			provided = r.Header.Get("X-Admin-Key")
		}
		if len(provided) != len(s.AdminKey) || subtle.ConstantTimeCompare([]byte(provided), []byte(s.AdminKey)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "authentication_error", "invalid administrator credential")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := bearer(r.Header.Get("Authorization"))
		if provided == "" {
			provided = r.Header.Get("x-api-key")
		}
		if s.APIKey != "" && len(provided) == len(s.APIKey) && subtle.ConstantTimeCompare([]byte(provided), []byte(s.APIKey)) == 1 {
			next.ServeHTTP(w, r.WithContext(contextWithKeyID(r.Context(), "environment")))
			return
		}
		keyID, valid, err := s.Store.AuthenticatedAPIKey(provided)
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "key_store_error", "API key verification failed")
			return
		}
		if !valid {
			writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "a valid API key is required")
			return
		}
		ctx := contextWithKeyID(r.Context(), keyID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) adminRoute(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case path == "/admin/api/accounts" && r.Method == http.MethodGet:
		s.listAccounts(w, r)
	case path == "/admin/api/accounts/import" && r.Method == http.MethodPost:
		s.importAccounts(w, r)
	case path == "/admin/api/accounts/oauth/start" && r.Method == http.MethodPost:
		s.startOAuth(w, r)
	case strings.HasPrefix(path, "/admin/api/accounts/oauth/") && strings.HasSuffix(path, "/poll") && r.Method == http.MethodPost:
		s.pollOAuth(w, r, strings.TrimSuffix(strings.TrimPrefix(path, "/admin/api/accounts/oauth/"), "/poll"))
	case path == "/admin/api/accounts" && r.Method == http.MethodDelete:
		s.deleteAccount(w, r)
	case path == "/admin/api/keys" && r.Method == http.MethodGet:
		keys, err := s.Store.ListAPIKeys()
		if err != nil {
			writeJSONError(w, 500, "storage_error", "API key storage is unavailable")
			return
		}
		writeJSON(w, 200, map[string]any{"items": keys})
	case path == "/admin/api/keys" && r.Method == http.MethodPost:
		s.createAPIKey(w, r)
	case strings.HasPrefix(path, "/admin/api/keys/") && r.Method == http.MethodPatch:
		id := strings.TrimPrefix(path, "/admin/api/keys/")
		if id == "" || strings.Contains(id, "/") {
			writeJSONError(w, 400, "invalid_request_error", "invalid key id")
			return
		}
		var request struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeJSON(w, r, &request, 4096); err != nil || request.Enabled == nil {
			writeJSONError(w, 400, "invalid_request_error", "enabled must be a boolean")
			return
		}
		if err := s.Store.SetAPIKeyEnabled(id, *request.Enabled); errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, 404, "not_found", "API key not found")
			return
		} else if err != nil {
			writeJSONError(w, 500, "storage_error", "API key could not be updated")
			return
		}
		writeJSON(w, 200, map[string]any{"id": id, "enabled": *request.Enabled})
	case strings.HasPrefix(path, "/admin/api/keys/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/admin/api/keys/")
		if id == "" || strings.Contains(id, "/") {
			writeJSONError(w, 400, "invalid_request_error", "invalid key id")
			return
		}
		if err := s.Store.DeleteAPIKey(id); err != nil {
			writeJSONError(w, 500, "storage_error", "could not delete API key")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "management endpoint not found")
	}
}

func (s *Server) listAccounts(w http.ResponseWriter, _ *http.Request) {
	accounts, err := s.Store.ListAccounts()
	if err != nil {
		writeJSONError(w, 500, "storage_error", "credential storage is unavailable")
		return
	}
	items := make([]credential.Metadata, 0, len(accounts))
	for _, account := range accounts {
		items = append(items, account.Public())
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) importAccounts(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(w, r, maxImportBody)
	if err != nil {
		writeJSONError(w, 413, "invalid_request_error", "import request is invalid or too large")
		return
	}
	var envelope struct {
		Region     string          `json:"region"`
		Credential json.RawMessage `json:"credential"`
	}
	var source []byte
	if json.Unmarshal(body, &envelope) == nil && len(envelope.Credential) > 0 && string(envelope.Credential) != "null" {
		source = envelope.Credential
	} else {
		var object map[string]json.RawMessage
		if json.Unmarshal(body, &object) == nil {
			_ = json.Unmarshal(object["region"], &envelope.Region)
			delete(object, "region")
			if normalized, marshalErr := json.Marshal(object); marshalErr == nil {
				source = normalized
			}
		} else {
			var list []json.RawMessage
			if json.Unmarshal(body, &list) == nil {
				source = body
			}
		}
	}
	if len(source) == 0 {
		writeJSONError(w, 400, "invalid_request_error", "credential JSON is invalid")
		return
	}
	results := credential.ParseBatch(source, envelope.Region)
	success, failed := 0, 0
	items := make([]map[string]any, 0, len(results))
	for _, result := range results {
		item := map[string]any{"index": result.Index}
		if result.Credential == nil {
			failed++
			item["status"], item["error"] = "failed", result.Error
		} else if err := s.Store.SaveAccount(*result.Credential); err != nil {
			failed++
			if errors.Is(err, store.ErrAccountExists) {
				item["error"] = "a different account is active; remove it before replacement"
			} else {
				item["error"] = "credential could not be stored"
			}
			item["status"] = "failed"
		} else {
			success++
			item["status"] = "imported"
			item["account"] = result.Credential.Public()
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"succeeded": success, "failed": failed, "items": items})
}

func (s *Server) startOAuth(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Region string `json:"region"`
	}
	if err := decodeJSON(w, r, &request, 4096); err != nil || (request.Region != "cn" && request.Region != "intl") {
		writeJSONError(w, 400, "invalid_request_error", "region must be cn or intl")
		return
	}
	login, err := s.Provider.StartLogin(r.Context(), request.Region)
	if err != nil {
		writeJSONError(w, 502, "upstream_error", "OAuth could not be started")
		return
	}
	writeJSON(w, 200, login)
}

func (s *Server) pollOAuth(w http.ResponseWriter, r *http.Request, id string) {
	if id == "" || strings.Contains(id, "/") {
		writeJSONError(w, 400, "invalid_request_error", "invalid OAuth session id")
		return
	}
	account, pending, err := s.Provider.PollLogin(r.Context(), id)
	if err != nil {
		writeJSON(w, 200, map[string]any{"status": "error", "message": "OAuth authorization failed or expired"})
		return
	}
	if pending {
		writeJSON(w, 200, map[string]any{"status": "pending"})
		return
	}
	if err := s.Store.SaveAccount(*account); err != nil {
		if errors.Is(err, store.ErrAccountExists) {
			writeJSONError(w, http.StatusConflict, "account_exists", "remove the current credential before adding a different account")
			return
		}
		writeJSONError(w, 500, "storage_error", "authorized credential could not be stored")
		return
	}
	writeJSON(w, 200, map[string]any{"status": "success", "account": account.Public()})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeJSONError(w, 400, "invalid_request_error", "account id is required")
		return
	}
	if err := s.Store.DeleteAccount(id); err != nil {
		writeJSONError(w, 500, "storage_error", "credential could not be deleted")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Note string `json:"note"`
	}
	if err := decodeJSON(w, r, &request, 4096); err != nil {
		writeJSONError(w, 400, "invalid_request_error", "key request is invalid")
		return
	}
	meta, key, err := s.Store.CreateAPIKey(request.Note)
	if err != nil {
		writeJSONError(w, 500, "storage_error", "API key could not be created")
		return
	}
	writeJSON(w, 201, map[string]any{"item": meta, "key": key})
}

func (s *Server) modelRoute(w http.ResponseWriter, r *http.Request) {
	keyID := requestKeyID(r)
	switch {
	case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
		models, stale, err := s.Gateway.Models(r.Context())
		if err != nil {
			apiErr, ok := err.(*gate.APIError)
			if ok {
				if apiErr.RetryAfter != "" {
					w.Header().Set("Retry-After", apiErr.RetryAfter)
				}
				writeOpenAIError(w, apiErr.Status, apiErr.Type, apiErr.Code, apiErr.Message)
			} else {
				writeOpenAIError(w, 502, "server_error", "model_catalog_error", "model catalog could not be loaded")
			}
			return
		}
		if stale {
			w.Header().Set("X-Model-Catalog-Stale", "true")
		}
		data := make([]map[string]any, 0, len(models))
		for _, model := range models {
			item := map[string]any{"id": model.ID, "object": "model", "owned_by": "workbuddy"}
			if model.Name != "" {
				item["name"] = model.Name
			}
			if model.MaxInputTokens > 0 {
				item["max_input_tokens"] = model.MaxInputTokens
			}
			if model.MaxOutputTokens > 0 {
				item["max_output_tokens"] = model.MaxOutputTokens
			}
			data = append(data, item)
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data})
	case r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost:
		body, err := readLimited(w, r, maxChatBody)
		if err != nil {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body exceeds the configured size limit")
			return
		}
		model, err := validateChat(body)
		if err != nil {
			writeOpenAIError(w, 400, "invalid_request_error", "invalid_chat_request", err.Error())
			return
		}
		if gate.IsUnsupportedMedia(body) {
			writeOpenAIError(w, 400, "invalid_request_error", "unsupported_content", "only text chat content is supported in this phase")
			return
		}
		if model == "" {
			writeOpenAIError(w, 400, "invalid_request_error", "model_required", "model is required")
			return
		}
		wrapped := &flushWriter{ResponseWriter: w}
		s.Gateway.Chat(wrapped, r, requestID(r), keyID, body)
	case r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens":
		writeJSON(w, http.StatusNotImplemented, map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": "Anthropic Messages is not implemented in this phase"}})
	case r.URL.Path == "/v1/responses":
		writeOpenAIError(w, http.StatusNotImplemented, "server_error", "not_implemented", "Responses API is not implemented in this phase")
	default:
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "model endpoint not found")
	}
}

func validateChat(body []byte) (string, error) {
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
		N      *int            `json:"n"`
		Stream json.RawMessage `json:"stream"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return "", errors.New("request body must be a JSON object")
	}
	if len(request.Stream) > 0 && !bytes.Equal(bytes.TrimSpace(request.Stream), []byte("true")) && !bytes.Equal(bytes.TrimSpace(request.Stream), []byte("false")) {
		return "", errors.New("stream must be a boolean")
	}
	if strings.TrimSpace(request.Model) == "" {
		return "", nil
	}
	if len(request.Messages) == 0 {
		return "", errors.New("messages must contain at least one message")
	}
	for _, message := range request.Messages {
		switch message.Role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return "", fmt.Errorf("unsupported message role %q", message.Role)
		}
	}
	if request.N != nil && *request.N != 1 {
		return "", errors.New("n must be 1 in this phase")
	}
	return request.Model, nil
}

func readLimited(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	defer r.Body.Close()
	reader := http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return body, nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any, limit int64) error {
	body, err := readLimited(w, r, limit)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("request contains trailing JSON")
	}
	return nil
}

func writeOpenAIError(w http.ResponseWriter, status int, errorType, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message, "type": errorType, "code": code}})
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message, "code": code}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func bearer(value string) string {
	if len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
		return strings.TrimSpace(value[7:])
	}
	return ""
}

func newRequestID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

type contextKey int

const (
	requestIDKey contextKey = iota
	apiKeyIDKey
)

func contextWithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}
func contextWithKeyID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, apiKeyIDKey, id)
}
func requestID(r *http.Request) string {
	value, _ := r.Context().Value(requestIDKey).(string)
	return value
}
func requestKeyID(r *http.Request) string {
	value, _ := r.Context().Value(apiKeyIDKey).(string)
	return value
}

type flushWriter struct{ http.ResponseWriter }

func (w *flushWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}
