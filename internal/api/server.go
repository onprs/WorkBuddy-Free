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
	"time"

	"github.com/onprs/workbuddy-free/internal/adminauth"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/protocol"
	"github.com/onprs/workbuddy-free/internal/protocol/anthropic"
	"github.com/onprs/workbuddy-free/internal/protocol/responses"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
	webui "github.com/onprs/workbuddy-free/web"
)

const maxImportBody = 16 << 20
const maxChatBody = 8 << 20

type Server struct {
	Store      *store.Store
	Gateway    *gate.Gateway
	Provider   *provider.Client
	Auth       *adminauth.Service
	APIKey     string
	Version    string
	LogDropped func() uint64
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

func (s *Server) runtimeMetrics(ctx context.Context) (map[string]any, error) {
	count, err := s.Store.AccountCount(ctx)
	if err != nil {
		return nil, err
	}
	accounts, states, err := s.Store.AccountSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var active, exhausted, cooling, invalid, disabled, expired int
	for _, account := range accounts {
		st := states[account.ID]
		switch gate.EffectiveStatus(account, st, now) {
		case "Active":
			active++
		case "Exhausted":
			exhausted++
		case "RateLimited", "Error":
			cooling++
		case "Invalid":
			invalid++
		case "Disabled":
			disabled++
		case "Expired":
			expired++
		}
	}
	inFlight := 0
	if s.Gateway != nil {
		inFlight, _ = s.Gateway.Concurrency()
	}
	var logDropped uint64
	if s.LogDropped != nil {
		logDropped = s.LogDropped()
	}
	version := s.Version
	if version == "" {
		version = "dev"
	}
	return map[string]any{
		"status":             "ok",
		"version":            version,
		"account_count":      count,
		"accounts_active":    active,
		"accounts_exhausted": exhausted,
		"accounts_cooling":   cooling,
		"accounts_invalid":   invalid,
		"accounts_disabled":  disabled,
		"accounts_expired":   expired,
		"in_flight":          inFlight,
		"log_dropped":        logDropped,
	}, nil
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	summary, err := s.runtimeMetrics(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "storage_error", "存储暂时不可用")
		return
	}
	writeJSON(w, http.StatusOK, summary)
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
		models, stale, err := s.Gateway.ModelsForKey(r.Context(), requestKeyID(r))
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
			if model.SupportsImages != nil {
				item["supports_images"] = *model.SupportsImages
			}
			if model.SupportsReasoning != nil {
				item["supports_reasoning"] = *model.SupportsReasoning
			}
			if model.SupportsToolCall != nil {
				item["supports_tool_call"] = *model.SupportsToolCall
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
			modelError(w, r, http.StatusBadRequest, "invalid_request_error", "unsupported_content", "仅支持文本与图片（image_url）输入，当前请求包含不支持的内容类型或无效图片格式")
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
	settings := s.Gateway.Settings()
	var format gate.Format
	var parse func([]byte) ([]byte, bool, error)
	if r.URL.Path == "/v1/messages" {
		if betas := r.Header.Values("anthropic-beta"); len(betas) > 0 {
			if !settings.ProtocolCompatMode || anthropic.UnsupportedBetaHeader(betas) {
				modelError(w, r, http.StatusBadRequest, "invalid_request_error", "unsupported_feature", "不支持 Anthropic beta 功能")
				return
			}
		}
		opts := anthropic.Options{
			CompatMode:                settings.ProtocolCompatMode,
			IncludeReasoning:          settings.ProtocolReasoningPassthrough,
			DowngradeForcedToolChoice: settings.DowngradeForcedToolChoice,
		}
		format = gate.Format{
			Name:     "anthropic_messages",
			IDPrefix: "msg_",
			Complete: func(c protocol.Completion, id string) (any, error) {
				return anthropic.CompleteWithOptions(c, id, opts)
			},
			Stream: func(id, model string, created int64, emit protocol.Emit) protocol.Stream {
				return anthropic.NewStreamWithOptions(id, model, created, emit, opts)
			},
		}
		parse = func(b []byte) ([]byte, bool, error) { return anthropic.ParseWithOptions(b, opts) }
	} else {
		opts := responses.Options{
			CompatMode:                settings.ProtocolCompatMode,
			IncludeReasoning:          settings.ProtocolReasoningPassthrough,
			DowngradeForcedToolChoice: settings.DowngradeForcedToolChoice,
		}
		format = gate.Format{
			Name:     "openai_responses",
			IDPrefix: "resp_",
			Complete: func(c protocol.Completion, id string) (any, error) {
				return responses.CompleteWithOptions(c, id, opts)
			},
			Stream: func(id, model string, created int64, emit protocol.Emit) protocol.Stream {
				return responses.NewStreamWithOptions(id, model, created, emit, opts)
			},
		}
		parse = func(b []byte) ([]byte, bool, error) { return responses.ParseWithOptions(b, opts) }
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
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过大小限制")
		} else {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "无法读取请求内容")
		}
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 格式无效或包含未知字段")
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "请求包含多余的 JSON")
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
