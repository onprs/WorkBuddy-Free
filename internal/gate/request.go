package gate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/protocol"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/scheduler"
	"github.com/onprs/workbuddy-free/internal/store"
)

const maxCrossAccountAttempts = 3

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
	settings := g.Settings()
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(settings.RequestTimeoutSeconds)*time.Second)
	defer cancel()
	entry.Model = input.Model

	stickyKey := sessionKey(r, keyID)
	sticky := stickyKey != ([32]byte{})
	requireImages := HasImageInput(body)
	exclude := make(map[string]struct{}, maxCrossAccountAttempts)
	maxAttempts := maxCrossAccountAttempts
	var (
		response *http.Response
		release  func()
		lastErr  error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		account, rel, totalCandidates, selErr := g.selectAccount(ctx, r, keyID, model, requireImages, exclude)
		if selErr != nil {
			if lastErr != nil {
				break
			}
			fail(selErr)
			return
		}
		if attempt == 0 {
			maxAttempts = min(maxCrossAccountAttempts, max(1, totalCandidates))
		}
		entry.AccountID = account.ID
		account, freshErr := g.freshAccount(ctx, account)
		if freshErr != nil {
			rel()
			exclude[account.ID] = struct{}{}
			lastErr = freshErr
			if !canRetryAcrossAccounts(ctx, r.Context(), freshErr, sticky, settings.StickyMode) {
				break
			}
			if sticky && settings.StickyMode != scheduler.StickyStrict {
				g.scheduler.Unbind(stickyKey, account.ID)
			}
			continue
		}
		if !account.Enabled {
			rel()
			exclude[account.ID] = struct{}{}
			lastErr = errNoAccount
			if sticky && settings.StickyMode == scheduler.StickyStrict {
				break
			}
			if sticky {
				g.scheduler.Unbind(stickyKey, account.ID)
			}
			continue
		}
		chatOpts := provider.ChatOptions{
			SessionID:                 sessionID,
			DefaultMaxTokens:          g.modelMaxOutputTokens(account, model),
			DowngradeForcedToolChoice: settings.DowngradeForcedToolChoice,
		}
		resp, chatErr := g.Provider.Chat(g.accountContext(ctx, account), account, body, chatOpts)
		refreshFailed := false
		if unauthorized(chatErr) && account.RefreshToken != "" {
			refreshed, refreshErr := g.refresh(ctx, account)
			if refreshErr == nil && !refreshed.Enabled {
				refreshErr = errNoAccount
			}
			if refreshErr == nil {
				account = refreshed
				chatOpts.DefaultMaxTokens = g.modelMaxOutputTokens(account, model)
				resp, chatErr = g.Provider.Chat(g.accountContext(ctx, account), account, body, chatOpts)
			} else {
				chatErr = refreshErr
				refreshFailed = true
			}
		}
		if chatErr == nil {
			response = resp
			release = rel
			lastErr = nil
			break
		}
		rel()
		g.logUpstreamFailure(account, input.Model, chatErr)
		if !refreshFailed {
			g.handleAttemptFailure(ctx, account, model, chatErr)
		}
		exclude[account.ID] = struct{}{}
		lastErr = chatErr
		if !canRetryAcrossAccounts(ctx, r.Context(), chatErr, sticky, settings.StickyMode) {
			break
		}
		if sticky && settings.StickyMode != scheduler.StickyStrict {
			g.scheduler.Unbind(stickyKey, account.ID)
		}
	}
	if response == nil {
		if lastErr == nil {
			lastErr = errNoAccount
		}
		fail(lastErr)
		return
	}
	defer release()
	defer response.Body.Close()
	if input.Stream {
		var err error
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
			entry.Result = classifyStreamError(ctx, r.Context(), err)
		}
		return
	}
	result, err := aggregateSSE(response.Body, model, metrics)
	if err != nil {
		apiErr := streamError(ctx)
		entry.Status = apiErr.Status
		entry.Result = classifyStreamError(ctx, r.Context(), err)
		WriteError(w, format.Name, apiErr)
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

func (g *Gateway) logUpstreamFailure(account credential.Credential, model string, err error) {
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		g.Logger.Warn("chat_upstream_failed", "region", account.Region, "account_id", account.ID, "model", model, "upstream_status", upstream.StatusCode, "upstream_code", upstream.Code)
	} else {
		g.Logger.Warn("chat_upstream_failed", "region", account.Region, "account_id", account.ID, "model", model, "error_class", "transport_or_schema")
	}
}

func (g *Gateway) handleAttemptFailure(ctx context.Context, account credential.Credential, model string, err error) {
	if ctx.Err() != nil {
		return
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		if upstream.StatusCode == http.StatusBadRequest && (upstream.Code == 11158 || upstream.Code == 11166) {
			g.markModelUnavailable(account.ID, model, upstream.Code)
			return
		}
		g.observeFailure(ctx, account, err)
		return
	}
	if isTransportError(err) {
		if markErr := g.Store.MarkAccountHealth(ctx, account, "Error", "upstream_transport_error", g.now().Add(15*time.Second)); markErr != nil {
			g.Logger.Warn("account_health_write_failed", "region", account.Region)
		}
	}
}

func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		return false
	}
	var unsupported *provider.UnsupportedFeatureError
	if errors.As(err, &unsupported) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return false
	}
	if errors.Is(err, credential.ErrInvalidDeviceToken) || errors.Is(err, provider.ErrQuotaUnsupported) || errors.Is(err, provider.ErrCheckinUnsupported) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func canRetryAcrossAccounts(ctx, reqCtx context.Context, err error, sticky bool, stickyMode string) bool {
	if err == nil || reqCtx.Err() != nil || ctx.Err() != nil {
		return false
	}
	var unsupported *provider.UnsupportedFeatureError
	if errors.As(err, &unsupported) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code == "upstream_credential_expired" || apiErr.Code == "no_available_account" {
			return !sticky || stickyMode != scheduler.StickyStrict
		}
		return false
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		switch upstream.StatusCode {
		case http.StatusUnauthorized, http.StatusPaymentRequired:
			return !sticky || stickyMode != scheduler.StickyStrict
		case http.StatusForbidden:
			if upstream.Code == 11140 {
				return !sticky || stickyMode != scheduler.StickyStrict
			}
			return false
		case http.StatusBadRequest:
			switch upstream.Code {
			case 11128, 11158, 11166:
				return !sticky || stickyMode != scheduler.StickyStrict
			default:
				return false
			}
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return !sticky
		default:
			return false
		}
	}
	if isTransportError(err) {
		return !sticky
	}
	return false
}

func classifyStreamError(ctx, reqCtx context.Context, err error) string {
	if reqCtx.Err() != nil {
		return "client_cancelled"
	}
	if ctx.Err() != nil {
		return "request_timeout"
	}
	switch {
	case errors.Is(err, errUpstreamSSEError):
		return "upstream_sse_error"
	case errors.Is(err, errSSEFrameTooLarge), errors.Is(err, bufio.ErrTooLong):
		return "sse_frame_too_large"
	case errors.Is(err, errUpstreamStreamEOF), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "upstream_stream_eof"
	case errors.Is(err, errUpstreamSSEMalformed):
		return "upstream_sse_malformed"
	default:
		return "stream_error"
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
			case 11135:
				value = &APIError{Status: 400, Type: "invalid_request_error", Code: "invalid_image_data", Message: "upstream could not decode or does not support the provided image"}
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
