package gate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

const maxSSEFrame = 4 << 20

type StreamMetrics struct {
	StartedAt time.Time
	TTFT      time.Duration
	Usage     json.RawMessage
	AccountID string
	RequestID string
}

type Gateway struct {
	Store    *store.Store
	Provider *provider.Client
	Logger   *slog.Logger

	cacheMu            sync.Mutex
	catalog            map[string]catalogCache
	flightMu           sync.Mutex
	flights            map[string]*refreshFlight
	refreshResults     map[string]credential.Credential
	refreshResultOrder []string
}

type catalogCache struct {
	models     []provider.Model
	expires    time.Time
	staleUntil time.Time
}

type refreshFlight struct {
	done    chan struct{}
	account credential.Credential
	err     error
}

type APIError struct {
	Status     int
	Type       string
	Code       string
	Message    string
	RetryAfter string
}

func (e *APIError) Error() string { return e.Message }

func New(db *store.Store, upstream *provider.Client, logger *slog.Logger) *Gateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{Store: db, Provider: upstream, Logger: logger, catalog: make(map[string]catalogCache), flights: make(map[string]*refreshFlight), refreshResults: make(map[string]credential.Credential)}
}

func (g *Gateway) Accounts() ([]credential.Credential, error) {
	return g.Store.ListAccounts()
}

func (g *Gateway) Models(ctx context.Context) ([]provider.Model, bool, error) {
	accounts, err := g.Store.ListAccounts()
	if err != nil {
		return nil, false, err
	}
	if len(accounts) == 0 || !accounts[0].Enabled {
		return nil, false, &APIError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "no_available_account", Message: "no active WorkBuddy credential is configured"}
	}
	account := accounts[0]
	now := time.Now()
	cacheKey := account.Region + "/" + account.ID
	g.cacheMu.Lock()
	cached, hasCache := g.catalog[cacheKey]
	if hasCache && now.Before(cached.expires) {
		models := append([]provider.Model(nil), cached.models...)
		g.cacheMu.Unlock()
		return models, false, nil
	}
	g.cacheMu.Unlock()
	var fetchErr error
	if account.ExpiresAt > 0 && now.Unix() >= account.ExpiresAt-60 {
		if account.RefreshToken == "" {
			fetchErr = &APIError{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "upstream_credential_expired", Message: "upstream credential is expired and has no refresh token"}
		} else {
			account, fetchErr = g.refresh(ctx, account)
		}
	}
	if fetchErr == nil && !account.Enabled {
		fetchErr = &APIError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "no_available_account", Message: "no active WorkBuddy credential is configured"}
	}
	var models []provider.Model
	if fetchErr == nil {
		models, fetchErr = g.Provider.Models(ctx, account)
	}
	if fetchErr == nil {
		entry := catalogCache{models: append([]provider.Model(nil), models...), expires: now.Add(5 * time.Minute), staleUntil: now.Add(time.Hour)}
		g.cacheMu.Lock()
		g.catalog[cacheKey] = entry
		g.cacheMu.Unlock()
		return models, false, nil
	}
	if hasCache && now.Before(cached.staleUntil) {
		return append([]provider.Model(nil), cached.models...), true, nil
	}
	var upstreamErr *provider.UpstreamError
	if errors.As(fetchErr, &upstreamErr) {
		g.Logger.Warn("model_catalog_failed", "region", account.Region, "account_id", account.ID, "upstream_status", upstreamErr.StatusCode, "upstream_code", upstreamErr.Code)
	} else {
		g.Logger.Warn("model_catalog_failed", "region", account.Region, "account_id", account.ID, "error_class", "transport_or_schema")
	}
	return nil, false, mapProviderError(fetchErr)
}

func (g *Gateway) Chat(w http.ResponseWriter, r *http.Request, requestID, keyID string, body []byte) {
	started := time.Now()
	model, _ := requestModel(body)
	accounts, err := g.Store.ListAccounts()
	metrics := &StreamMetrics{StartedAt: started, RequestID: requestID}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "storage_error", "credential storage is unavailable")
		g.logRequest(requestID, keyID, "", http.StatusInternalServerError, started, "storage_error", metrics)
		return
	}
	if len(accounts) == 0 || !accounts[0].Enabled {
		writeError(w, http.StatusServiceUnavailable, "server_error", "no_available_account", "no active WorkBuddy credential is configured")
		g.logRequest(requestID, keyID, model, http.StatusServiceUnavailable, started, "no_available_account", metrics)
		return
	}
	account := accounts[0]
	metrics.AccountID = account.ID
	if account.ExpiresAt > 0 && time.Now().Unix() >= account.ExpiresAt-60 {
		if account.RefreshToken == "" {
			writeError(w, http.StatusUnauthorized, "authentication_error", "upstream_credential_expired", "upstream credential is expired and has no refresh token")
			g.logRequest(requestID, keyID, model, http.StatusUnauthorized, started, "upstream_credential_expired", metrics)
			return
		}
		updated, refreshErr := g.refresh(r.Context(), account)
		if refreshErr != nil {
			writeError(w, http.StatusUnauthorized, "authentication_error", "upstream_credential_expired", "upstream credential is expired and could not be refreshed")
			g.logRequest(requestID, keyID, model, http.StatusUnauthorized, started, "upstream_credential_expired", metrics)
			return
		}
		account = updated
	}
	if !account.Enabled {
		writeError(w, http.StatusServiceUnavailable, "server_error", "no_available_account", "no active WorkBuddy credential is configured")
		g.logRequest(requestID, keyID, model, http.StatusServiceUnavailable, started, "no_available_account", metrics)
		return
	}
	response, err := g.Provider.Chat(r.Context(), account, body)
	if err != nil {
		var upstream *provider.UpstreamError
		if errors.As(err, &upstream) && upstream.StatusCode == http.StatusUnauthorized && account.RefreshToken != "" {
			updated, refreshErr := g.refresh(r.Context(), account)
			if refreshErr == nil {
				account = updated
				if !account.Enabled {
					writeError(w, http.StatusServiceUnavailable, "server_error", "no_available_account", "no active WorkBuddy credential is configured")
					g.logRequest(requestID, keyID, model, http.StatusServiceUnavailable, started, "no_available_account", metrics)
					return
				}
				response, err = g.Provider.Chat(r.Context(), account, body)
			}
		}
	}
	if err != nil {
		var upstreamErr *provider.UpstreamError
		if errors.As(err, &upstreamErr) {
			g.Logger.Warn("chat_upstream_failed", "account_id", account.ID, "model", model, "upstream_status", upstreamErr.StatusCode, "upstream_code", upstreamErr.Code)
		} else {
			g.Logger.Warn("chat_upstream_failed", "account_id", account.ID, "model", model, "error_class", "transport_or_schema")
		}
		apiErr := mapProviderError(err)
		if apiErr.RetryAfter != "" {
			w.Header().Set("Retry-After", apiErr.RetryAfter)
		}
		writeError(w, apiErr.Status, apiErr.Type, apiErr.Code, apiErr.Message)
		g.logRequest(requestID, keyID, model, apiErr.Status, started, apiErr.Code, metrics)
		return
	}
	defer response.Body.Close()
	stream, _ := requestStream(body)
	if stream {
		err = forwardSSE(w, r.Context(), response.Body, metrics)
		status := http.StatusOK
		kind := "success"
		if err != nil {
			kind = "stream_error"
			if r.Context().Err() != nil {
				kind = "client_cancelled"
			}
		}
		g.logRequest(requestID, keyID, model, status, started, kind, metrics)
		return
	}
	result, aggregateErr := aggregateSSE(response.Body, model, metrics)
	if aggregateErr != nil {
		writeError(w, http.StatusBadGateway, "server_error", "upstream_stream_error", "upstream stream ended before a complete response")
		g.logRequest(requestID, keyID, model, http.StatusBadGateway, started, "upstream_stream_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(result)
	g.logRequest(requestID, keyID, model, http.StatusOK, started, "success", metrics)
}

func (g *Gateway) refresh(ctx context.Context, old credential.Credential) (credential.Credential, error) {
	if err := ctx.Err(); err != nil {
		return credential.Credential{}, err
	}
	resultKey := old.ID + "\x00" + old.AccessToken
	g.flightMu.Lock()
	if updated, ok := g.refreshResults[resultKey]; ok {
		g.flightMu.Unlock()
		current, err := g.Store.GetAccount(old.ID)
		if err == nil && current.AccessToken == updated.AccessToken && current.RefreshToken == updated.RefreshToken {
			return current, nil
		}
		g.flightMu.Lock()
		delete(g.refreshResults, resultKey)
	}
	if flight := g.flights[old.ID]; flight != nil {
		g.flightMu.Unlock()
		select {
		case <-flight.done:
			return flight.account, flight.err
		case <-ctx.Done():
			return credential.Credential{}, ctx.Err()
		}
	}
	flight := &refreshFlight{done: make(chan struct{})}
	g.flights[old.ID] = flight
	g.flightMu.Unlock()

	controlTimeout := g.Provider.ControlTimeout
	if controlTimeout <= 0 {
		controlTimeout = 30 * time.Second
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), controlTimeout)
	updated, err := g.Provider.Refresh(refreshCtx, old)
	cancel()
	if err == nil {
		updated, err = g.Store.UpdateAccountCredential(old, updated)
	}
	flight.account, flight.err = updated, err
	g.flightMu.Lock()
	if err == nil {
		g.refreshResults[resultKey] = updated
		g.refreshResultOrder = append(g.refreshResultOrder, resultKey)
		if len(g.refreshResultOrder) > 64 {
			oldest := g.refreshResultOrder[0]
			g.refreshResultOrder = g.refreshResultOrder[1:]
			delete(g.refreshResults, oldest)
		}
	}
	delete(g.flights, old.ID)
	close(flight.done)
	g.flightMu.Unlock()
	return updated, err
}

func (g *Gateway) logRequest(requestID, keyID, model string, status int, started time.Time, result string, metrics ...*StreamMetrics) {
	attributes := []any{"request_id", requestID, "api_key_id", keyID, "protocol", "openai_chat", "model", model,
		"status", status, "duration_ms", time.Since(started).Milliseconds(), "result", result}
	if len(metrics) > 0 && metrics[0] != nil && metrics[0].AccountID != "" {
		attributes = append(attributes, "account_id", metrics[0].AccountID)
	}
	if len(metrics) > 0 && metrics[0] != nil {
		metric := metrics[0]
		if metric.TTFT > 0 {
			attributes = append(attributes, "ttft_ms", metric.TTFT.Milliseconds())
		}
		var usage map[string]json.RawMessage
		if json.Unmarshal(metric.Usage, &usage) == nil {
			for _, field := range [][2]string{{"prompt_tokens", "input_tokens"}, {"completion_tokens", "output_tokens"}, {"total_tokens", "total_tokens"}, {"prompt_cache_hit_tokens", "prompt_cache_hit_tokens"}, {"cache_read_input_tokens", "cache_read_input_tokens"}} {
				var value int64
				if json.Unmarshal(usage[field[0]], &value) == nil {
					attributes = append(attributes, field[1], value)
				}
			}
		}
	}
	g.Logger.Info("model_request", attributes...)
}

func mapProviderError(err error) *APIError {
	var unsupported *provider.UnsupportedFeatureError
	if errors.As(err, &unsupported) {
		return &APIError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "unsupported_feature", Message: unsupported.Error()}
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		switch upstream.StatusCode {
		case http.StatusUnauthorized:
			return &APIError{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "upstream_unauthorized", Message: "upstream rejected the credential"}
		case http.StatusTooManyRequests:
			return &APIError{Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "upstream_rate_limited", Message: "upstream rate limit reached", RetryAfter: upstream.RetryAfter}
		case http.StatusServiceUnavailable:
			return &APIError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "upstream_unavailable", Message: "upstream service is unavailable", RetryAfter: upstream.RetryAfter}
		default:
			return &APIError{Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", Message: "upstream request failed"}
		}
	}
	return &APIError{Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", Message: "upstream request failed"}
}

func writeError(w http.ResponseWriter, status int, errorType, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": message, "type": errorType, "code": code}})
}

func requestModel(body []byte) (string, error) {
	var request struct {
		Model string `json:"model"`
	}
	err := json.Unmarshal(body, &request)
	return request.Model, err
}

func requestStream(body []byte) (bool, error) {
	var request struct {
		Stream bool `json:"stream"`
	}
	err := json.Unmarshal(body, &request)
	return request.Stream, err
}

type toolState struct {
	id        string
	name      strings.Builder
	arguments strings.Builder
}

func aggregateSSE(reader io.Reader, requestedModel string, metrics ...*StreamMetrics) ([]byte, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxSSEFrame)
	var content, reasoning strings.Builder
	var responseID, model, finish string
	var created int64
	var usage json.RawMessage
	tools := make(map[int]*toolState)
	order := make([]int, 0)
	seenDone := false
	processChunk := func(chunk map[string]json.RawMessage) error {
		if isUpstreamError(chunk) {
			return errors.New("upstream sent an error event")
		}
		if len(metrics) > 0 && metrics[0] != nil {
			if raw := chunk["usage"]; len(raw) > 0 && string(raw) != "null" {
				metrics[0].Usage = append(metrics[0].Usage[:0], raw...)
			}
		}
		_ = json.Unmarshal(chunk["id"], &responseID)
		_ = json.Unmarshal(chunk["model"], &model)
		_ = json.Unmarshal(chunk["created"], &created)
		if raw, ok := chunk["usage"]; ok && string(raw) != "null" {
			usage = append(usage[:0], raw...)
		}
		var choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
				ToolCalls []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		}
		if raw := chunk["choices"]; len(raw) != 0 {
			if err := json.Unmarshal(raw, &choices); err != nil {
				return err
			}
		}
		for _, choice := range choices {
			if len(metrics) > 0 && metrics[0] != nil && metrics[0].TTFT == 0 && !metrics[0].StartedAt.IsZero() && (choice.Delta.Content != "" || choice.Delta.Reasoning != "" || len(choice.Delta.ToolCalls) > 0) {
				metrics[0].TTFT = time.Since(metrics[0].StartedAt)
			}
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.Reasoning)
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finish = *choice.FinishReason
			}
			for position, fragment := range choice.Delta.ToolCalls {
				index := position
				if fragment.Index != nil {
					index = *fragment.Index
				}
				state := tools[index]
				if state == nil {
					state = &toolState{}
					tools[index] = state
					order = append(order, index)
				}
				if fragment.ID != "" {
					state.id = fragment.ID
				}
				state.name.WriteString(fragment.Function.Name)
				state.arguments.WriteString(fragment.Function.Arguments)
			}
		}
		return nil
	}
	dataLines := make([]string, 0, 1)
	eventBytes := 0
	processEvent := func() error {
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		eventBytes = 0
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			seenDone = true
			return nil
		}
		chunks, err := decodeJSONObjects(data)
		if err != nil {
			return err
		}
		for _, chunk := range chunks {
			if err := processChunk(chunk); err != nil {
				return err
			}
		}
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			if err := processEvent(); err != nil {
				return nil, err
			}
			if seenDone {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			eventBytes += len(line) + 1
			if eventBytes > maxSSEFrame {
				return nil, errors.New("SSE event exceeded size limit")
			}
			dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !seenDone && len(dataLines) > 0 {
		if err := processEvent(); err != nil {
			return nil, err
		}
	}
	if !seenDone || finish == "" {
		return nil, errors.New("incomplete upstream stream")
	}
	if len(metrics) > 0 && metrics[0] != nil {
		metrics[0].Usage = append(metrics[0].Usage[:0], usage...)
	}
	sort.Ints(order)
	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(order) > 0 {
		calls := make([]map[string]any, 0, len(order))
		for _, index := range order {
			state := tools[index]
			if state.id == "" || state.name.Len() == 0 {
				return nil, fmt.Errorf("tool call %d is incomplete", index)
			}
			calls = append(calls, map[string]any{"id": state.id, "type": "function", "function": map[string]string{"name": state.name.String(), "arguments": state.arguments.String()}})
		}
		message["tool_calls"] = calls
	}
	if model == "" {
		model = requestedModel
	}
	if responseID == "" {
		responseID = "chatcmpl-" + metricsRequestID(metrics)
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	result := map[string]any{"id": responseID, "object": "chat.completion", "created": created, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}}
	if len(usage) > 0 {
		result["usage"] = usage
	}
	return json.Marshal(result)
}

func metricsRequestID(metrics []*StreamMetrics) string {
	if len(metrics) > 0 && metrics[0] != nil && metrics[0].RequestID != "" {
		return metrics[0].RequestID
	}
	return "unknown"
}

func decodeJSONObjects(data string) ([]map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(strings.NewReader(data))
	objects := make([]map[string]json.RawMessage, 0, 1)
	for {
		var object map[string]json.RawMessage
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if object == nil {
			return nil, errors.New("SSE data must contain a JSON object")
		}
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		return nil, errors.New("SSE data contains no JSON object")
	}
	return objects, nil
}

func forwardSSE(w http.ResponseWriter, rctx context.Context, reader io.Reader, metrics ...*StreamMetrics) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		return errors.New("response writer does not support streaming")
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxSSEFrame)
	frame := make([]byte, 0, 4096)
	dataLines := make([]string, 0, 1)
	terminal := false
	finished := false
	flushFrame := func() error {
		if len(frame) == 0 {
			_, err := io.WriteString(w, "\n")
			flusher.Flush()
			return err
		}
		if len(frame)+1 > maxSSEFrame {
			writeSSEError(w, flusher)
			return errors.New("SSE event exceeded size limit")
		}
		data := strings.Join(dataLines, "\n")
		if data != "" && data != "[DONE]" {
			objects, decodeErr := decodeJSONObjects(data)
			if decodeErr != nil {
				writeSSEError(w, flusher)
				return fmt.Errorf("invalid upstream SSE JSON: %w", decodeErr)
			}
			encodedObjects := make([][]byte, 0, len(objects))
			changed := len(objects) > 1
			for _, object := range objects {
				if len(metrics) > 0 && metrics[0] != nil {
					if metrics[0].TTFT == 0 && !metrics[0].StartedAt.IsZero() && streamHasOutput(object) {
						metrics[0].TTFT = time.Since(metrics[0].StartedAt)
					}
					if raw := object["usage"]; len(raw) > 0 && string(raw) != "null" {
						metrics[0].Usage = append(metrics[0].Usage[:0], raw...)
					}
				}
				if isUpstreamError(object) {
					writeSSEError(w, flusher)
					return errors.New("upstream SSE error event")
				}
				var choices []struct {
					Finish *string `json:"finish_reason"`
				}
				if raw := object["choices"]; len(raw) > 0 && json.Unmarshal(raw, &choices) == nil {
					for _, choice := range choices {
						if choice.Finish != nil && *choice.Finish != "" {
							finished = true
						}
					}
				}
				encoded, normalized, err := normalizeUpstreamChunk(object, len(objects) > 1)
				if err != nil {
					writeSSEError(w, flusher)
					return err
				}
				changed = changed || normalized
				encodedObjects = append(encodedObjects, encoded)
			}
			if changed {
				lines := strings.Split(strings.TrimSuffix(string(frame), "\n"), "\n")
				var prefix strings.Builder
				for _, line := range lines {
					if !strings.HasPrefix(line, "data:") {
						prefix.WriteString(line)
						prefix.WriteByte('\n')
					}
				}
				for _, encoded := range encodedObjects {
					if _, err := io.WriteString(w, prefix.String()+"data: "+string(encoded)+"\n\n"); err != nil {
						return err
					}
					flusher.Flush()
				}
				frame = frame[:0]
				dataLines = dataLines[:0]
				return nil
			}
		}
		if data == "[DONE]" {
			if terminal {
				return nil
			}
			terminal = true
		}
		frame = append(frame, '\n')
		if _, err := w.Write(frame); err != nil {
			return err
		}
		flusher.Flush()
		frame = frame[:0]
		dataLines = dataLines[:0]
		return nil
	}
	for {
		if err := rctx.Err(); err != nil {
			return err
		}
		if !scanner.Scan() {
			break
		}
		line := scanner.Text()
		if len(frame)+len(line)+1 > maxSSEFrame {
			writeSSEError(w, flusher)
			return errors.New("SSE event exceeded size limit")
		}
		if line == "" {
			if err := flushFrame(); err != nil {
				return err
			}
			if terminal {
				return nil
			}
			continue
		}
		frame = append(frame, line...)
		frame = append(frame, '\n')
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		if rctx.Err() == nil {
			writeSSEError(w, flusher)
		}
		return err
	}
	if len(frame) > 0 {
		if err := flushFrame(); err != nil {
			return err
		}
	}
	if !terminal && !finished && rctx.Err() == nil {
		writeSSEError(w, flusher)
		return errors.New("upstream SSE ended without a terminal event")
	}
	if finished && !terminal && rctx.Err() == nil {
		if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
			return err
		}
		flusher.Flush()
	}
	return nil
}

func normalizeUpstreamChunk(object map[string]json.RawMessage, forceEncode bool) ([]byte, bool, error) {
	rawChoices, exists := object["choices"]
	if !exists {
		if !forceEncode {
			return nil, false, nil
		}
		encoded, err := json.Marshal(object)
		return encoded, false, err
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil {
		return nil, false, err
	}
	changed := false
	for _, choice := range choices {
		if rawFinish := choice["finish_reason"]; len(rawFinish) > 0 {
			var finish string
			if json.Unmarshal(rawFinish, &finish) == nil && finish == "" {
				choice["finish_reason"] = json.RawMessage("null")
				changed = true
			}
		}
		rawDelta, exists := choice["delta"]
		if !exists {
			continue
		}
		var delta map[string]json.RawMessage
		if err := json.Unmarshal(rawDelta, &delta); err != nil {
			return nil, false, err
		}
		for name, raw := range delta {
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				continue
			}
			empty := value == nil
			switch typed := value.(type) {
			case string:
				empty = typed == ""
			case []any:
				empty = len(typed) == 0
			case map[string]any:
				empty = len(typed) == 0
			}
			if empty {
				delete(delta, name)
				changed = true
			}
		}
		encodedDelta, err := json.Marshal(delta)
		if err != nil {
			return nil, false, err
		}
		choice["delta"] = encodedDelta
	}
	if !changed && !forceEncode {
		return nil, false, nil
	}
	if !changed {
		encoded, err := json.Marshal(object)
		return encoded, false, err
	}
	encodedChoices, err := json.Marshal(choices)
	if err != nil {
		return nil, false, err
	}
	object["choices"] = encodedChoices
	encoded, err := json.Marshal(object)
	return encoded, true, err
}

func streamHasOutput(object map[string]json.RawMessage) bool {
	var choices []struct {
		Delta struct {
			Content   string            `json:"content"`
			Reasoning string            `json:"reasoning_content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
	}
	if json.Unmarshal(object["choices"], &choices) != nil {
		return false
	}
	for _, choice := range choices {
		if choice.Delta.Content != "" || choice.Delta.Reasoning != "" || len(choice.Delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func isUpstreamError(object map[string]json.RawMessage) bool {
	if raw, ok := object["error"]; ok && string(raw) != "null" && len(raw) > 0 {
		return true
	}
	if _, hasChoices := object["choices"]; hasChoices {
		return false
	}
	var code int
	if json.Unmarshal(object["code"], &code) == nil && code != 0 {
		return true
	}
	return false
}

func writeSSEError(w http.ResponseWriter, flusher http.Flusher) {
	_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream stream failed\",\"type\":\"server_error\",\"code\":\"upstream_error\"}}\n\n")
	flusher.Flush()
}

func IsUnsupportedMedia(body []byte) bool {
	var request struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return true
	}
	for _, message := range request.Messages {
		if len(message.Content) == 0 || message.Content[0] == '"' || string(message.Content) == "null" {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(message.Content, &parts) != nil {
			return true
		}
		for _, part := range parts {
			if part.Type != "text" {
				return true
			}
		}
	}
	return false
}

var _ context.Context
