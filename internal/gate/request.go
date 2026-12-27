package gate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/protocol"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

type StreamMetrics struct {
	StartedAt time.Time
	TTFT      time.Duration
	Usage     json.RawMessage
	RequestID string
}

type APIError struct {
	Status                          int
	Type, Code, Message, RetryAfter string
}

func (e *APIError) Error() string { return e.Message }

type Format struct {
	Name     string
	IDPrefix string
	Complete func(protocol.Completion, string) (any, error)
	Stream   func(string, string, int64, protocol.Emit) protocol.Stream
}

func (g *Gateway) Chat(w http.ResponseWriter, r *http.Request, requestID, keyID string, body []byte) {
	g.Complete(w, r, requestID, keyID, body, Format{Name: "openai_chat"})
}

func (g *Gateway) Complete(w http.ResponseWriter, r *http.Request, requestID, keyID string, body []byte, format Format) {
	started := time.Now()
	metrics := &StreamMetrics{StartedAt: started, RequestID: requestID}
	entry := store.RequestLog{RequestID: requestID, KeyID: keyID, Protocol: format.Name, StartedAt: started, Status: 200, Result: "success"}
	defer func() { g.logRequest(entry, metrics) }()
	fail := func(err error) {
		apiErr := mapProviderError(err)
		entry.Status, entry.Result = apiErr.Status, apiErr.Code
		WriteError(w, format.Name, apiErr)
	}
	sessionID, sessionErr := clientSessionSeed(r)
	if sessionErr != nil {
		fail(sessionErr)
		return
	}
	var input struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.Unmarshal(body, &input) != nil || strings.TrimSpace(input.Model) == "" {
		fail(&APIError{Status: 400, Type: "invalid_request_error", Code: "invalid_chat_request", Message: "a valid model is required"})
		return
	}
	model := input.Model
	for _, rule := range g.Rules() {
		if rule.ID == model || (rule.Alias != "" && rule.Alias == model) {
			if !rule.Enabled {
				fail(errNoModel)
				return
			}
			model = rule.ID
			break
		}
	}
	if model != input.Model {
		var request map[string]json.RawMessage
		if err := json.Unmarshal(body, &request); err != nil {
			fail(err)
			return
		}
		request["model"], _ = json.Marshal(model)
		body, _ = json.Marshal(request)
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(g.Settings().RequestTimeoutSeconds)*time.Second)
	defer cancel()
	account, release, err := g.selectAccount(ctx, r, keyID, model)
	if err != nil {
		fail(err)
		return
	}
	defer release()
	entry.Model, entry.AccountID = input.Model, account.ID
	account, err = g.freshAccount(ctx, account)
	if err != nil {
		fail(err)
		return
	}
	if !account.Enabled {
		fail(errNoAccount)
		return
	}
	chatOpts := provider.ChatOptions{
		SessionID:        sessionID,
		DefaultMaxTokens: g.modelMaxOutputTokens(account, model),
	}
	response, err := g.Provider.Chat(g.accountContext(ctx, account), account, body, chatOpts)
	if unauthorized(err) && account.RefreshToken != "" {
		account, err = g.refresh(ctx, account)
		if err == nil && !account.Enabled {
			err = errNoAccount
		}
		if err == nil {
			chatOpts.DefaultMaxTokens = g.modelMaxOutputTokens(account, model)
			response, err = g.Provider.Chat(g.accountContext(ctx, account), account, body, chatOpts)
		}
	}
	if err != nil {
		var upstream *provider.UpstreamError
		if errors.As(err, &upstream) {
			g.Logger.Warn("chat_upstream_failed", "region", account.Region, "account_id", account.ID, "model", input.Model, "upstream_status", upstream.StatusCode, "upstream_code", upstream.Code)
		} else {
			g.Logger.Warn("chat_upstream_failed", "region", account.Region, "account_id", account.ID, "model", input.Model, "error_class", "transport_or_schema")
		}
		g.observeFailure(ctx, account, err)
		fail(err)
		return
	}
	defer response.Body.Close()
	if input.Stream {
		if format.Stream == nil {
			err = forwardSSE(w, ctx, response.Body, metrics)
		} else {
			emit := newEmitter(w)
			stream := format.Stream(format.IDPrefix+requestID, input.Model, started.Unix(), emit.Write)
			err = mapStream(ctx, response.Body, stream, metrics)
			if err != nil && r.Context().Err() == nil {
				if !emit.started {
					fail(streamError(ctx))
					return
				}
				_ = stream.Fail("upstream_stream_error", "upstream stream did not complete successfully")
			}
		}
		if err != nil {
			entry.Result = "stream_error"
			if r.Context().Err() != nil {
				entry.Result = "client_cancelled"
			} else if ctx.Err() != nil {
				entry.Result = "request_timeout"
			}
		}
		return
	}
	result, err := aggregateSSE(response.Body, model, metrics)
	if err != nil {
		fail(streamError(ctx))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if format.Complete != nil {
		var completion protocol.Completion
		if err := json.Unmarshal(result, &completion); err != nil {
			fail(streamError(ctx))
			return
		}
		completion.Model = input.Model
		converted, err := format.Complete(completion, format.IDPrefix+requestID)
		if err != nil {
			fail(streamError(ctx))
			return
		}
		if err := json.NewEncoder(w).Encode(converted); err != nil {
			entry.Result = "client_cancelled"
		}
		return
	}
	if _, err := w.Write(result); err != nil {
		entry.Result = "client_cancelled"
	}
}

func streamError(ctx context.Context) *APIError {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return timeoutError
	}
	return &APIError{Status: 502, Type: "server_error", Code: "upstream_stream_error", Message: "upstream stream did not complete successfully"}
}

func (g *Gateway) logRequest(entry store.RequestLog, metrics *StreamMetrics) {
	entry.DurationMS = time.Since(metrics.StartedAt).Milliseconds()
	if metrics.TTFT > 0 {
		ttft := metrics.TTFT.Milliseconds()
		entry.TTFTMS = &ttft
	}
	usage := protocol.ReadUsage(metrics.Usage)
	entry.InputTokens, entry.OutputTokens, entry.TotalTokens, entry.CachedTokens = usage.Input, usage.Output, usage.Total, usage.Cached
	if g.Record != nil {
		g.Record(entry)
	}
	attrs := []any{"request_id", entry.RequestID, "key_id", entry.KeyID, "account_id", entry.AccountID, "protocol", entry.Protocol, "model", entry.Model, "status", entry.Status, "duration_ms", entry.DurationMS, "result", entry.Result}
	for _, field := range []struct {
		name  string
		value *int64
	}{{"ttft_ms", entry.TTFTMS}, {"input_tokens", entry.InputTokens}, {"output_tokens", entry.OutputTokens}, {"total_tokens", entry.TotalTokens}, {"cached_tokens", entry.CachedTokens}} {
		if field.value != nil {
			attrs = append(attrs, field.name, *field.value)
		}
	}
	g.Logger.Info("model_request", attrs...)
}

var timeoutError = &APIError{Status: 504, Type: "server_error", Code: "request_timeout", Message: "upstream request timed out"}

func mapProviderError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return timeoutError
	}
	if errors.Is(err, context.Canceled) {
		return &APIError{Status: 499, Type: "server_error", Code: "client_cancelled", Message: "client closed the request"}
	}
	var unsupported *provider.UnsupportedFeatureError
	if errors.As(err, &unsupported) {
		return &APIError{Status: 400, Type: "invalid_request_error", Code: "unsupported_feature", Message: "the upstream does not support this request feature"}
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		var value *APIError
		switch upstream.StatusCode {
		case 400:
			switch upstream.Code {
			case 11128:
				value = &APIError{Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_channel_verification", Message: "upstream rejected the request during channel verification"}
			case 11115:
				value = &APIError{Status: 400, Type: "invalid_request_error", Code: "context_length_exceeded", Message: "request prompt exceeds upstream context length limit"}
			case 11158:
				value = &APIError{Status: 400, Type: "invalid_request_error", Code: "upstream_model_not_in_plan", Message: "upstream account plan does not include this model"}
			case 11166:
				value = &APIError{Status: 400, Type: "invalid_request_error", Code: "upstream_model_offline", Message: "upstream model is offline or unavailable"}
			default:
				value = &APIError{Status: 400, Type: "invalid_request_error", Code: "upstream_invalid_request", Message: "upstream rejected the request format or parameters"}
			}
		case 401, 403:
			if upstream.StatusCode == 403 && upstream.Code == 11140 {
				value = &APIError{Status: 502, Type: "server_error", Code: "upstream_account_restricted", Message: "upstream restricted this account from model requests"}
			} else {
				value = &APIError{Status: 502, Type: "server_error", Code: "upstream_unauthorized", Message: "upstream rejected the configured account or model permission"}
			}
		case 402:
			value = &APIError{Status: 429, Type: "rate_limit_error", Code: "upstream_quota_exhausted", Message: "upstream reported exhausted account quota"}
		case 404:
			value = &APIError{Status: 404, Type: "invalid_request_error", Code: "upstream_not_found", Message: "upstream model or endpoint is unavailable"}
		case 429:
			value = &APIError{Status: 429, Type: "rate_limit_error", Code: "upstream_rate_limited", Message: "upstream rate limit reached"}
		case 503:
			value = &APIError{Status: 503, Type: "server_error", Code: "upstream_unavailable", Message: "upstream service unavailable"}
		}
		if value != nil {
			value.RetryAfter = upstream.RetryAfter
			return value
		}
	}
	return &APIError{Status: 502, Type: "server_error", Code: "upstream_error", Message: "upstream request failed"}
}

func WriteError(w http.ResponseWriter, format string, err *APIError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err.RetryAfter != "" {
		w.Header().Set("Retry-After", err.RetryAfter)
	}
	w.WriteHeader(err.Status)
	if format == "anthropic_messages" {
		kind := "api_error"
		switch err.Status {
		case 400, 413:
			kind = "invalid_request_error"
		case 401:
			kind = "authentication_error"
		case 403:
			kind = "permission_error"
		case 404:
			kind = "not_found_error"
		case 429:
			kind = "rate_limit_error"
		case 503:
			kind = "overloaded_error"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": err.Message}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Message, "type": err.Type, "code": err.Code, "param": nil}})
}
