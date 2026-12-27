package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/onprs/workbuddy-free/internal/adminauth"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/protocol/anthropic"
	"github.com/onprs/workbuddy-free/internal/protocol/responses"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
	webui "github.com/onprs/workbuddy-free/web"
)

const maxImportBody = 16 << 20
const maxChatBody = 8 << 20

type Server struct {
	Store    *store.Store
	Gateway  *gate.Gateway
	Provider *provider.Client
	Auth     *adminauth.Service
	APIKey   string
	Version  string
}

func (s *Server) ManagementHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	if s.Auth != nil {
		authHandler := s.Auth.Handler()
		mux.Handle("/admin/session", authHandler)
		mux.Handle("/admin/session/", authHandler)
	}
	mux.Handle("/admin/api/", s.requireAdmin(http.HandlerFunc(s.adminRoute)))
	mux.Handle("/", webui.Handler())
	return s.requestIDs(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		mux.ServeHTTP(w, r)
	}))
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
			writeJSONError(w, http.StatusInternalServerError, "request_id_error", "无法初始化请求")
			return
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(contextWithRequestID(r.Context(), id)))
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	count, err := s.Store.AccountCount(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "storage_error", "存储暂时不可用")
		return
	}
	version := s.Version
	if version == "" {
		version = "dev"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": version, "account_count": count})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Auth == nil || !s.Auth.Authorized(r) {
			writeJSONError(w, http.StatusUnauthorized, "authentication_error", "管理会话已过期或无权访问")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Values("Authorization")
		headerKeys := r.Header.Values("x-api-key")
		if len(authorization) > 1 || len(headerKeys) > 1 || (len(authorization) == 1 && strings.TrimSpace(authorization[0]) != "" && !strings.HasPrefix(strings.ToLower(authorization[0]), "bearer ")) || (len(authorization) == 1 && len(headerKeys) == 1 && bearer(authorization[0]) != headerKeys[0]) {
			modelError(w, r, http.StatusBadRequest, "invalid_request_error", "ambiguous_api_key", "只能提供一个有效的 API key")
			return
		}
		provided := ""
		if len(authorization) == 1 {
			provided = bearer(authorization[0])
		}
		if len(headerKeys) == 1 {
			provided = headerKeys[0]
		}
		if s.APIKey != "" && len(provided) == len(s.APIKey) && subtle.ConstantTimeCompare([]byte(provided), []byte(s.APIKey)) == 1 {
			next.ServeHTTP(w, r.WithContext(contextWithKeyID(r.Context(), "environment")))
			return
		}
		keyID, valid, err := s.Store.AuthenticatedAPIKey(provided)
		if err != nil {
			modelError(w, r, http.StatusInternalServerError, "server_error", "key_store_error", "API key 验证失败")
			return
		}
		if !valid {
			modelError(w, r, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "需要有效的 API key")
			return
		}
		next.ServeHTTP(w, r.WithContext(contextWithKeyID(r.Context(), keyID)))
	})
}

func (s *Server) modelRoute(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		models, stale, err := s.Gateway.Models(r.Context())
		if err != nil {
			var apiErr *gate.APIError
			if errors.As(err, &apiErr) {
				gate.WriteError(w, "openai_chat", apiErr)
			} else {
				gate.WriteError(w, "openai_chat", &gate.APIError{Status: http.StatusBadGateway, Type: "server_error", Code: "model_catalog_error", Message: "无法读取动态模型目录"})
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
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		body, err := readLimited(w, r, maxChatBody)
		if err != nil {
			modelError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "请求超过 8 MiB 或无法读取")
			return
		}
		if err := validateChat(body); err != nil {
			modelError(w, r, http.StatusBadRequest, "invalid_request_error", "invalid_chat_request", err.Error())
			return
		}
		if gate.IsUnsupportedMedia(body) {
			modelError(w, r, http.StatusBadRequest, "invalid_request_error", "unsupported_content", "当前上游没有可验证的非文本输入支持")
			return
		}
		s.Gateway.Chat(w, r, requestID(r), requestKeyID(r), body)
	case r.Method == http.MethodPost && (r.URL.Path == "/v1/responses" || r.URL.Path == "/v1/messages"):
		s.adaptedCompletion(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/count_tokens":
		modelError(w, r, http.StatusNotImplemented, "server_error", "count_tokens_unsupported", "上游没有可验证的 token-count 端点")
	default:
		modelError(w, r, http.StatusNotFound, "invalid_request_error", "not_found", "未找到模型接口")
	}
}

func (s *Server) adaptedCompletion(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(w, r, maxChatBody)
	if err != nil {
		modelError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "请求超过 8 MiB 或无法读取")
		return
	}
	format := gate.Format{Name: "openai_responses", IDPrefix: "resp_", Complete: responses.Complete, Stream: responses.NewStream}
	parse := responses.Parse
	if r.URL.Path == "/v1/messages" {
		format = gate.Format{Name: "anthropic_messages", IDPrefix: "msg_", Complete: anthropic.Complete, Stream: anthropic.NewStream}
		parse = anthropic.Parse
		if len(r.Header.Values("anthropic-beta")) > 0 {
			modelError(w, r, http.StatusBadRequest, "invalid_request_error", "unsupported_feature", "不支持 Anthropic beta 功能")
			return
		}
	}
	chat, _, err := parse(body)
	if err != nil {
		modelError(w, r, http.StatusBadRequest, "invalid_request_error", "invalid_or_unsupported_request", "请求格式无效或包含不支持的功能")
		return
	}
	s.Gateway.Complete(w, r, requestID(r), requestKeyID(r), chat, format)
}

func modelError(w http.ResponseWriter, r *http.Request, status int, typ, code, message string) {
	format := "openai_chat"
	if r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens" {
		format = "anthropic_messages"
	}
	gate.WriteError(w, format, &gate.APIError{Status: status, Type: typ, Code: code, Message: message})
}

func validateChat(body []byte) error {
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
		N      *int            `json:"n"`
		Stream json.RawMessage `json:"stream"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&request); err != nil {
		return errors.New("请求必须为有效 JSON")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return errors.New("请求必须只包含一个 JSON 对象")
	}
	trimmedStream := bytes.TrimSpace(request.Stream)
	if len(trimmedStream) > 0 && !bytes.Equal(trimmedStream, []byte("true")) && !bytes.Equal(trimmedStream, []byte("false")) && !bytes.Equal(trimmedStream, []byte("null")) {
		return errors.New("stream 必须为布尔值")
	}
	if strings.TrimSpace(request.Model) == "" {
		return errors.New("必须指定模型")
	}
	if len(request.Messages) == 0 {
		return errors.New("messages 至少需要一条消息")
	}
	for _, message := range request.Messages {
		switch message.Role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return errors.New("消息角色无效")
		}
	}
	if request.N != nil && *request.N != 1 {
		return errors.New("当前每个请求只支持一个 choice")
	}
	return nil
}

func readLimited(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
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
		return errors.New("请求包含多余的 JSON")
	}
	return nil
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
