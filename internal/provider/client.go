package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

const (
	userAgentCN   = "CLI/2.191.3 CodeBuddy/2.191.3"
	userAgentIntl = "WorkBuddy/5.8.3 WorkBuddy AI/5.8.3 CLI/2.63.2"
)

var ErrLoginPending = errors.New("authorization is still pending")

type UnsupportedFeatureError struct{ Feature string }

func (e *UnsupportedFeatureError) Error() string { return "unsupported upstream feature: " + e.Feature }

type UpstreamError struct {
	StatusCode int
	Code       int
	Message    string
	RetryAfter string
}

func (e *UpstreamError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("upstream returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("upstream returned application error %d", e.Code)
}

type Model struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	MaxInputTokens  int64  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens int64  `json:"max_output_tokens,omitempty"`
}

type Client struct {
	HTTP           *http.Client
	Bases          map[string]string
	UA             string
	ControlTimeout time.Duration
	mu             sync.Mutex
	logins         map[string]*loginSession
}

func New(timeout time.Duration) *Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &Client{
		HTTP: &http.Client{Transport: transport},
		Bases: map[string]string{
			"cn":   "https://copilot.tencent.com",
			"intl": "https://www.workbuddy.ai",
		},
		UA:             userAgentCN,
		ControlTimeout: timeout,
		logins:         make(map[string]*loginSession),
	}
}

func (c *Client) base(region string) (string, error) {
	base := strings.TrimRight(c.Bases[region], "/")
	if base == "" {
		return "", fmt.Errorf("unsupported credential region %q", region)
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("upstream base must be an HTTPS URL")
	}
	return base, nil
}

func (c *Client) request(ctx context.Context, method, endpoint string, body []byte, cred *credential.Credential) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", c.UA)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if cred != nil {
		if cred.AccessToken != "" {
			req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
		}
		req.Header.Set("X-Product", "SaaS")
		if cred.Region == "intl" {
			req.Header.Set("User-Agent", userAgentIntl)
		} else {
			req.Header.Set("User-Agent", userAgentCN)
		}
		if strings.HasSuffix(endpoint, "/v3/config") {
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			if cred.Region == "cn" {
				req.Header.Set("X-Client-Version", "2.191.3")
				req.Header.Set("X-Client-Platform", "linux")
				req.Header.Set("X-Client-Product", "CodeBuddy")
			} else {
				req.Header.Set("X-IDE-Type", "WorkBuddy")
				req.Header.Set("X-IDE-Name", "WorkBuddy")
				req.Header.Set("X-IDE-Version", "5.8.3")
			}
		} else if strings.HasSuffix(endpoint, "/v2/enterprises/personal/models") {
			req.Header.Set("X-Client-ID", "codebuddy-cli")
			req.Header.Set("X-Client-Version", "2.191.3")
		}
		if cred.UID != "" {
			req.Header.Set("X-User-Id", cred.UID)
		}
		if cred.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", cred.EnterpriseID)
		}
		if cred.Domain != "" {
			req.Header.Set("X-Domain", cred.Domain)
		}
	}
	return c.HTTP.Do(req)
}

func (c *Client) Chat(ctx context.Context, account credential.Credential, raw []byte) (*http.Response, error) {
	base, err := c.base(account.Region)
	if err != nil {
		return nil, err
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	request["stream"] = json.RawMessage("true")
	if rawChoice, exists := request["tool_choice"]; exists {
		normalized, normalizeErr := normalizeToolChoice(rawChoice)
		if normalizeErr != nil {
			return nil, normalizeErr
		}
		request["tool_choice"] = normalized
	}
	if _, exists := request["stream_options"]; !exists {
		request["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	resp, err := c.request(ctx, http.MethodPost, base+"/v2/chat/completions", body, &account)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	return nil, readUpstreamError(resp)
}

func normalizeToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	var choice string
	if json.Unmarshal(raw, &choice) == nil {
		return raw, nil
	}
	var object struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &object); err != nil || strings.TrimSpace(object.Type) == "" {
		return nil, &UnsupportedFeatureError{Feature: "tool_choice must be a string"}
	}
	switch strings.ToLower(strings.TrimSpace(object.Type)) {
	case "auto", "none", "required":
		return json.Marshal(strings.ToLower(strings.TrimSpace(object.Type)))
	case "function":
		return nil, &UnsupportedFeatureError{Feature: "forced function tool_choice"}
	default:
		return nil, &UnsupportedFeatureError{Feature: "tool_choice type " + object.Type}
	}
}

func (c *Client) Models(ctx context.Context, account credential.Credential) ([]Model, error) {
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	base, err := c.base(account.Region)
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, path := range []string{"/v3/config", "/v2/enterprises/personal/models"} {
		resp, err := c.request(ctx, http.MethodGet, base+path, nil, &account)
		if err != nil {
			return nil, err
		}
		models, err := parseModelResponse(resp)
		if err == nil {
			return models, nil
		}
		var upstream *UpstreamError
		if errors.As(err, &upstream) && (upstream.StatusCode == http.StatusUnauthorized || upstream.StatusCode == http.StatusForbidden || upstream.StatusCode == http.StatusTooManyRequests) {
			return nil, err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

func parseModelResponse(resp *http.Response) ([]Model, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, readUpstreamErrorBody(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 4<<20 {
		return nil, errors.New("model catalog response exceeded 4 MiB")
	}
	return parseModels(raw)
}

func parseModels(raw []byte) ([]Model, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("invalid model catalog JSON: %w", err)
	}
	var data json.RawMessage
	if envelopeData, ok := root["data"]; ok {
		var code struct {
			Code int `json:"code"`
		}
		if json.Unmarshal(raw, &code) == nil && code.Code != 0 {
			return nil, &UpstreamError{Code: code.Code}
		}
		data = envelopeData
	} else {
		data = raw
	}
	var wrapper struct {
		Models []struct {
			ID              string `json:"id"`
			Name            string `json:"name"`
			MaxInputTokens  int64  `json:"maxInputTokens"`
			MaxOutputTokens int64  `json:"maxOutputTokens"`
		} `json:"models"`
		Agents []struct {
			Name   string   `json:"name"`
			Models []string `json:"models"`
		} `json:"agents"`
		Agent struct {
			Agents []struct {
				Name   string   `json:"name"`
				Models []string `json:"models"`
			} `json:"agents"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil || wrapper.Models == nil {
		var direct []struct {
			ID              string `json:"id"`
			Name            string `json:"name"`
			MaxInputTokens  int64  `json:"maxInputTokens"`
			MaxOutputTokens int64  `json:"maxOutputTokens"`
		}
		if err := json.Unmarshal(data, &direct); err != nil {
			return nil, errors.New("model catalog has no models array")
		}
		wrapper.Models = direct
	}
	allowed := make(map[string]struct{})
	agents := wrapper.Agents
	if len(agents) == 0 {
		agents = wrapper.Agent.Agents
	}
	filterToCLI := false
	for _, agent := range agents {
		if strings.EqualFold(strings.TrimSpace(agent.Name), "cli") {
			filterToCLI = true
			for _, id := range agent.Models {
				allowed[strings.TrimSpace(id)] = struct{}{}
			}
		}
	}
	models := make([]Model, 0, len(wrapper.Models))
	seen := make(map[string]struct{}, len(wrapper.Models))
	for _, item := range wrapper.Models {
		id := strings.TrimSpace(item.ID)
		if filterToCLI {
			if _, ok := allowed[id]; !ok {
				continue
			}
		}
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		models = append(models, Model{ID: id, Name: strings.TrimSpace(item.Name), MaxInputTokens: item.MaxInputTokens, MaxOutputTokens: item.MaxOutputTokens})
	}
	if len(models) == 0 {
		return nil, errors.New("model catalog contains no usable models")
	}
	return models, nil
}

func readUpstreamError(resp *http.Response) error {
	defer resp.Body.Close()
	return readUpstreamErrorBody(resp)
}

func readUpstreamErrorBody(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var envelope struct {
		Code  int    `json:"code"`
		Msg   string `json:"msg"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &envelope)
	message := envelope.Msg
	code := envelope.Code
	if envelope.Error != nil {
		message = envelope.Error.Message
		if envelope.Error.Code != 0 {
			code = envelope.Error.Code
		}
	}
	return &UpstreamError{StatusCode: resp.StatusCode, Code: code, Message: message, RetryAfter: resp.Header.Get("Retry-After")}
}

func decodeEnvelope(raw []byte) (json.RawMessage, int, string, error) {
	var envelope struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, 0, "", fmt.Errorf("invalid upstream envelope: %w", err)
	}
	if envelope.Code != 0 {
		if envelope.Code == 11217 {
			return nil, envelope.Code, envelope.Msg, ErrLoginPending
		}
		return nil, envelope.Code, envelope.Msg, &UpstreamError{Code: envelope.Code, Message: envelope.Msg}
	}
	return envelope.Data, 0, envelope.Msg, nil
}

func readJSONResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, readUpstreamErrorBody(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil {
		return nil, err
	}
	if len(body) > 1<<20 {
		return nil, errors.New("upstream JSON response exceeded 1 MiB")
	}
	return body, nil
}
