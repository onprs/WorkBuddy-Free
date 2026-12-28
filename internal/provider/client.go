package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/transport"
)

const (
	cnCLIVersion         = "2.191.3"
	userAgentCN          = "CLI/2.191.3 CodeBuddy/2.191.3"
	intlCLIVersion       = "2.143.1"
	userAgentIntlCLI     = "CLI/2.143.1 CodeBuddy/2.143.1"
	intlCatalogVersion   = "5.8.3"
	userAgentIntlCatalog = "WorkBuddy/5.8.3 WorkBuddy AI/5.8.3 CLI/2.63.2"
)

var ErrLoginPending = errors.New("authorization is still pending")
var ErrQuotaUnsupported = errors.New("quota is unsupported by this upstream")

// Quota contains only values returned by the upstream resource summary.
type Quota struct {
	Remaining *float64
	Total     *float64
	Unit      string
	Plan      string
	ResetAt   int64
}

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
	ID                string `json:"id"`
	Name              string `json:"name,omitempty"`
	MaxInputTokens    int64  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens   int64  `json:"max_output_tokens,omitempty"`
	SupportsImages    *bool  `json:"supports_images,omitempty"`
	SupportsReasoning *bool  `json:"supports_reasoning,omitempty"`
	SupportsToolCall  *bool  `json:"supports_tool_call,omitempty"`
}

type Client struct {
	HTTP                *http.Client
	Bases               map[string]string
	UA                  string
	IntlDeviceToken     string
	IntlDeviceTokenFile string
	ControlTimeout      time.Duration
	ResolveHTTP         func(context.Context, string) (*http.Client, error)
	pool                *transport.Pool
	mu                  sync.Mutex
	logins              map[string]*loginSession
	starting            int
}

func New(timeout time.Duration) *Client {
	pool := transport.NewPool()
	client, _ := pool.Client("", timeout)
	return &Client{
		HTTP: client,
		Bases: map[string]string{
			"cn":   "https://copilot.tencent.com",
			"intl": "https://www.workbuddy.ai",
		},
		UA:             userAgentCN,
		ControlTimeout: timeout,
		pool:           pool,
		logins:         make(map[string]*loginSession),
	}
}

func (c *Client) httpClient(ctx context.Context) (*http.Client, error) {
	var client *http.Client
	var err error
	if c.ResolveHTTP != nil {
		client, err = c.ResolveHTTP(ctx, transport.ProxyID(ctx))
	} else if id := transport.ProxyID(ctx); id == "" {
		client = c.HTTP
	} else {
		client, err = c.pool.Client(id, c.ControlTimeout)
	}
	if err != nil {
		return nil, err
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy, nil
}

func (c *Client) TestProxy(ctx context.Context) (time.Duration, error) {
	client, err := c.httpClient(ctx)
	if err != nil {
		return 0, err
	}
	target := "https://www.workbuddy.ai/"
	if base, err := c.base("intl"); err == nil {
		target = base + "/"
	}
	started := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return time.Since(started), nil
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
	return c.requestWithHeaders(ctx, method, endpoint, body, cred, nil)
}

func (c *Client) requestWithHeaders(ctx context.Context, method, endpoint string, body []byte, cred *credential.Credential, extra http.Header) (*http.Response, error) {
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
			req.Header.Set("User-Agent", userAgentIntlCatalog)
		} else {
			req.Header.Set("User-Agent", userAgentCN)
		}
		if strings.Contains(endpoint, "/billing/meter/") {
			req.Header.Set("X-IDE-Type", "WorkBuddy")
			if cred.Region == "intl" {
				req.Header.Set("X-IDE-Name", "WorkBuddy")
				req.Header.Set("X-IDE-Version", intlCatalogVersion)
			} else {
				req.Header.Set("X-IDE-Name", "WorkBuddy")
			}
			if origin := endpointOrigin(endpoint); origin != "" {
				req.Header.Set("Origin", origin)
				req.Header.Set("Referer", origin+"/")
			}
		}
		if strings.HasSuffix(endpoint, "/v3/config") {
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			if cred.Region == "cn" {
				req.Header.Set("X-Client-Version", cnCLIVersion)
				req.Header.Set("X-Client-Platform", "linux")
				req.Header.Set("X-Client-Product", "CodeBuddy")
				if id, err := newHexUUID(); err == nil {
					req.Header.Set("X-Request-ID", id)
				}
			} else {
				req.Header.Set("Accept", "application/json")
				if origin := endpointOrigin(endpoint); origin != "" {
					req.Header.Set("Origin", origin)
					req.Header.Set("Referer", origin+"/")
				}
				req.Header.Set("X-IDE-Type", "WorkBuddy")
				req.Header.Set("X-IDE-Name", "WorkBuddy")
				req.Header.Set("X-IDE-Version", intlCatalogVersion)
				req.Header.Set("X-Private-Data", "true")
				req.Header.Set("X-Codebuddy-Request", "1")
				req.Header.Set("X-Agent-Intent", "craft")
				req.Header.Set("X-Agent-Purpose", "conversation")
				req.Header.Set("X-Agent-Type", "main")
			}
		} else if strings.HasSuffix(endpoint, "/v2/enterprises/personal/models") {
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			req.Header.Set("X-Client-ID", "codebuddy-cli")
			if cred.Region == "intl" {
				req.Header.Set("User-Agent", userAgentIntlCLI)
				req.Header.Set("X-Client-Version", intlCLIVersion)
				if origin := endpointOrigin(endpoint); origin != "" {
					req.Header.Set("Origin", origin)
					req.Header.Set("Referer", origin+"/")
				}
			} else {
				req.Header.Set("X-Client-Version", cnCLIVersion)
			}
		}
		if cred.UID != "" {
			req.Header.Set("X-User-Id", cred.UID)
		}
		if cred.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", cred.EnterpriseID)
			req.Header.Set("X-Tenant-Id", cred.EnterpriseID)
		}
		if cred.Domain != "" {
			req.Header.Set("X-Domain", cred.Domain)
		}
	}
	for name, values := range extra {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	client, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

// Quota calls the read-only summary described at
// https://github.com/xiaoran7/cpa-gate/blob/4cba2d9c0e110f988e6d2b703657440f236d573d/lib/upstream/sync.mjs
// and its contract at docs/workbuddy-integration.md (third-party implementation evidence;
// the upstream does not publish this contract).
// It never mutates resource packages or account state.
func (c *Client) Quota(ctx context.Context, account credential.Credential) (Quota, error) {
	base, err := c.base(account.Region)
	if err != nil {
		return Quota{}, err
	}
	if account.AccessToken == "" {
		return Quota{}, errors.New("credential has no access token")
	}
	if account.Domain == "" {
		if account.Region == "cn" {
			account.Domain = "www.codebuddy.cn"
		} else {
			account.Domain = "www.workbuddy.ai"
		}
	}
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	endpoint := base + "/billing/meter/get-user-resource-summary"
	resp, err := c.request(ctx, http.MethodPost, endpoint, []byte("{}"), &account)
	if err != nil {
		return Quota{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Quota{}, readUpstreamError(resp)
	}
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	resp.Body.Close()
	if readErr != nil {
		return Quota{}, readErr
	}
	if len(raw) > 1<<20 {
		return Quota{}, errors.New("quota response exceeded 1 MiB")
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Quota{}, fmt.Errorf("invalid quota response: %w", err)
	}
	if envelope.Code != 0 {
		return Quota{}, &UpstreamError{Code: envelope.Code}
	}
	var data struct {
		SubscriptionPackageName string `json:"SubscriptionPackageName"`
		Packages                []struct {
			Name   string          `json:"PackageName"`
			Code   string          `json:"PackageCode"`
			Remain json.RawMessage `json:"CycleRemainCapacity"`
			Total  json.RawMessage `json:"CycleTotalCapacity"`
			Unit   string          `json:"CapacityUnit"`
		} `json:"Packages"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return Quota{}, fmt.Errorf("invalid quota summary: %w", err)
	}
	if data.Packages == nil {
		var top struct {
			SubscriptionPackageName string `json:"SubscriptionPackageName"`
			Packages                []struct {
				Name   string          `json:"PackageName"`
				Code   string          `json:"PackageCode"`
				Remain json.RawMessage `json:"CycleRemainCapacity"`
				Total  json.RawMessage `json:"CycleTotalCapacity"`
				Unit   string          `json:"CapacityUnit"`
			} `json:"Packages"`
		}
		if err := json.Unmarshal(raw, &top); err != nil {
			return Quota{}, fmt.Errorf("invalid quota summary: %w", err)
		}
		data.Packages = top.Packages
		if data.SubscriptionPackageName == "" {
			data.SubscriptionPackageName = top.SubscriptionPackageName
		}
	}
	quota := Quota{Plan: strings.TrimSpace(data.SubscriptionPackageName)}
	var remain, total float64
	var gotRemain, gotTotal bool
	unitSet := false
	for _, pkg := range data.Packages {
		if v, ok := quotaNumber(pkg.Remain); ok {
			remain += v
			gotRemain = true
		}
		if v, ok := quotaNumber(pkg.Total); ok {
			total += v
			gotTotal = true
		}
		unit := normalizeQuotaUnit(pkg.Unit)
		if !unitSet {
			quota.Unit = unit
			unitSet = true
		} else if unit != "" && quota.Unit != "" && unit != quota.Unit {
			return Quota{}, ErrQuotaUnsupported
		} else if quota.Unit == "" && unit != "" {
			quota.Unit = unit
		}
		if quota.Plan == "" {
			quota.Plan = pkg.Name
			if quota.Plan == "" {
				quota.Plan = pkg.Code
			}
		}
	}
	if len(data.Packages) == 0 || (!gotRemain && !gotTotal) {
		return Quota{}, ErrQuotaUnsupported
	}
	if gotRemain {
		quota.Remaining = &remain
	}
	if gotTotal {
		quota.Total = &total
	}
	return quota, nil
}

// QuotaWithExpiry 在 Quota 基础上补充查询资源明细端点，尽量获取最早到期时间戳（失败不影响主额度返回）。
func (c *Client) QuotaWithExpiry(ctx context.Context, account credential.Credential) (Quota, error) {
	quota, err := c.Quota(ctx, account)
	if err != nil {
		return quota, err
	}
	base, baseErr := c.base(account.Region)
	if baseErr != nil {
		return quota, nil
	}
	account = c.billingAccount(account)
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	if resetAt := c.earliestQuotaResetAt(ctx, base, account); resetAt > 0 {
		quota.ResetAt = resetAt
	}
	return quota, nil
}

func normalizeQuotaUnit(unit string) string {
	trimmed := strings.TrimSpace(unit)
	switch strings.ToLower(trimmed) {
	case "credit", "credits":
		return "credits"
	default:
		return trimmed
	}
}

func (c *Client) earliestQuotaResetAt(ctx context.Context, base string, account credential.Credential) int64 {
	resp, err := c.request(ctx, http.MethodPost, base+"/v2/billing/meter/get-user-resource", []byte("{}"), &account)
	if err != nil {
		return 0
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		return 0
	}
	data, _, _, err := decodeEnvelope(raw)
	if err != nil || len(data) == 0 {
		return 0
	}
	var wrapper struct {
		Response struct {
			Data struct {
				Accounts []struct {
					CycleRemain      json.RawMessage `json:"CycleCapacityRemainPrecise"`
					CycleRemainAlt   json.RawMessage `json:"CycleCapacityRemain"`
					Remain           json.RawMessage `json:"CapacityRemainPrecise"`
					RemainAlt        json.RawMessage `json:"CapacityRemain"`
					CycleEndTime     string          `json:"CycleEndTime"`
					DeductionEndTime int64           `json:"DeductionEndTime"`
				} `json:"Accounts"`
			} `json:"Data"`
		} `json:"Response"`
	}
	if json.Unmarshal(data, &wrapper) != nil {
		return 0
	}
	now := time.Now()
	var earliest int64
	for _, acc := range wrapper.Response.Data.Accounts {
		remain := firstPositiveNumber(acc.CycleRemain, acc.CycleRemainAlt, acc.Remain, acc.RemainAlt)
		if remain <= 0 {
			continue
		}
		exp := parseResourceExpiry(acc.CycleEndTime, acc.DeductionEndTime)
		if exp <= now.Unix() {
			continue
		}
		if earliest == 0 || exp < earliest {
			earliest = exp
		}
	}
	return earliest
}

func firstPositiveNumber(values ...json.RawMessage) float64 {
	for _, raw := range values {
		if v, ok := quotaNumber(raw); ok && v > 0 {
			return v
		}
	}
	return 0
}

var beijingZone = time.FixedZone("UTC+8", 8*3600)

func parseResourceExpiry(cycleEnd string, deductionEndMs int64) int64 {
	cycleEnd = strings.TrimSpace(cycleEnd)
	if cycleEnd != "" && !strings.HasPrefix(cycleEnd, "9999-") {
		for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
			if ts, err := time.ParseInLocation(layout, cycleEnd, beijingZone); err == nil {
				return ts.Unix()
			}
		}
	}
	if deductionEndMs > 1e12 {
		// 忽略超长占位时间（如 2035 年以后）
		sec := deductionEndMs / 1000
		if sec < time.Now().AddDate(5, 0, 0).Unix() {
			return sec
		}
	} else if deductionEndMs > 0 && deductionEndMs < time.Now().AddDate(5, 0, 0).Unix() {
		return deductionEndMs
	}
	return 0
}

func quotaNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return v, err == nil
	}
	return 0, false
}

func (c *Client) Chat(ctx context.Context, account credential.Credential, raw []byte, opts ChatOptions) (*http.Response, error) {
	base, err := c.base(account.Region)
	if err != nil {
		return nil, err
	}
	body, err := prepareChatRequestBodyWithOptions(raw, opts.DefaultMaxTokens, opts.DowngradeForcedToolChoice)
	if err != nil {
		return nil, err
	}
	token, err := c.intlDeviceToken(account)
	if err != nil {
		return nil, err
	}
	if account.Region == "intl" {
		account.DeviceToken = token
	}
	req, err := buildChatRequest(ctx, base, account, body, opts.SessionID)
	if err != nil {
		return nil, err
	}
	client, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	return nil, readUpstreamError(resp)
}

type chatIdentity struct {
	conversationID string
	requestID      string
	messageID      string
	traceID        string
	spanID         string
}

func newChatIdentity(accountID, sessionID string) (chatIdentity, error) {
	sessionID = strings.TrimSpace(sessionID)
	var conversationID uuid.UUID
	if sessionID == "" {
		id, err := uuid.NewRandom()
		if err != nil {
			return chatIdentity{}, err
		}
		conversationID = id
	} else {
		conversationID = uuid.NewSHA1(uuid.NameSpaceURL, []byte(accountID+"\x00"+sessionID))
	}
	requestID, err := newHexUUID()
	if err != nil {
		return chatIdentity{}, err
	}
	messageID, err := newHexUUID()
	if err != nil {
		return chatIdentity{}, err
	}
	traceID, err := newHexUUID()
	if err != nil {
		return chatIdentity{}, err
	}
	spanSource, err := newHexUUID()
	if err != nil {
		return chatIdentity{}, err
	}
	return chatIdentity{
		conversationID: conversationID.String(),
		requestID:      requestID,
		messageID:      messageID,
		traceID:        traceID,
		spanID:         spanSource[:16],
	}, nil
}

func newHexUUID() (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(id.String(), "-", ""), nil
}

// intlDeviceToken 解析国际站 Chat 可用真实设备令牌。
// 优先级：WG_INTL_DEVICE_TOKEN > WG_INTL_DEVICE_TOKEN_FILE > 凭据 device_token。
// 所有来源缺失时返回空字符串；网关不生成或伪造令牌。
func (c *Client) intlDeviceToken(account credential.Credential) (string, error) {
	if account.Region != "intl" {
		return "", nil
	}
	raw := c.IntlDeviceToken
	if strings.TrimSpace(raw) == "" && c.IntlDeviceTokenFile != "" {
		fileToken, err := readDeviceTokenFile(c.IntlDeviceTokenFile, account.UID)
		if err != nil {
			return "", err
		}
		raw = fileToken
	}
	if strings.TrimSpace(raw) == "" {
		raw = account.DeviceToken
	}
	return credential.NormalizeDeviceToken(raw)
}

func readDeviceTokenFile(path, uid string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat device token path: %w", err)
	}
	target := path
	if info.IsDir() {
		name := deviceTokenFilename(uid)
		if name == "" {
			return "", nil
		}
		found := false
		for _, candidateName := range []string{name + ".txt", name} {
			candidate := filepath.Join(path, candidateName)
			stat, statErr := os.Stat(candidate)
			if statErr == nil {
				if stat.IsDir() {
					continue
				}
				target = candidate
				found = true
				break
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				return "", fmt.Errorf("stat device token file: %w", statErr)
			}
		}
		if !found {
			return "", nil
		}
	}
	file, err := os.Open(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open device token file: %w", err)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, credential.MaxDeviceTokenBytes+129))
	if err != nil {
		return "", fmt.Errorf("read device token file: %w", err)
	}
	if len(raw) > credential.MaxDeviceTokenBytes+128 {
		return "", credential.ErrInvalidDeviceToken
	}
	return credential.NormalizeDeviceToken(string(raw))
}

func deviceTokenFilename(uid string) string {
	uid = strings.TrimSpace(uid)
	if uid == "" || uid == "." || uid == ".." || filepath.Base(uid) != uid || strings.ContainsAny(uid, `/\`) || strings.ContainsRune(uid, 0) {
		return ""
	}
	return uid
}

func conversationHeaders(accountID, sessionID string) (http.Header, error) {
	identity, err := newChatIdentity(accountID, sessionID)
	if err != nil {
		return nil, err
	}
	headers := make(http.Header, 3)
	headers.Set("X-Conversation-ID", identity.conversationID)
	headers.Set("X-Conversation-Request-ID", identity.requestID)
	headers.Set("X-Conversation-Message-ID", identity.messageID)
	return headers, nil
}

// buildChatRequest 构造与官方区域客户端一致的 /v2/chat/completions 出站请求。
// 国内站对齐 Linux CodeBuddy CLI 2.191.3（gzip 压缩、无 Origin/Referer/X-No-*）；
// 国际站对齐 CLI 会话协议（未压缩 JSON，不混用目录桌面 UA，不发送 refresh token）。
// 国际站在用户合法提供真实设备令牌时附加 X-Device-Token，不生成或伪造。
func buildChatRequest(ctx context.Context, base string, account credential.Credential, body []byte, sessionID string) (*http.Request, error) {
	identity, err := newChatIdentity(account.ID, sessionID)
	if err != nil {
		return nil, err
	}
	wireBody := body
	if account.Region == "cn" {
		wireBody, err = gzipCompress(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/chat/completions", bytes.NewReader(wireBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("X-Product", "SaaS")
	req.Header.Set("X-Conversation-ID", identity.conversationID)
	req.Header.Set("X-Conversation-Request-ID", identity.requestID)
	req.Header.Set("X-Root-Request-ID", identity.requestID)
	req.Header.Set("X-Conversation-Message-ID", identity.messageID)
	req.Header.Set("X-Request-ID", identity.messageID)
	req.Header.Set("X-Trace-ID", identity.traceID)
	req.Header.Set("traceparent", "00-"+identity.traceID+"-"+identity.spanID+"-01")
	req.Header.Set("b3", identity.traceID+"-"+identity.spanID+"-1")
	req.Header.Set("X-B3-TraceId", identity.traceID)
	req.Header.Set("X-B3-SpanId", identity.spanID)
	req.Header.Set("X-B3-Sampled", "1")

	if account.Region == "cn" {
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgentCN)
		req.Header.Set("X-Client-Version", cnCLIVersion)
		req.Header.Set("X-Client-Platform", "linux")
		req.Header.Set("X-Client-Product", "CodeBuddy")
		req.Header.Set("X-IDE-Type", "CLI")
		req.Header.Set("X-IDE-Name", "CLI")
		req.Header.Set("X-IDE-Version", cnCLIVersion)
		req.Header.Set("X-Private-Data", "false")
		req.Header.Set("X-Codebuddy-Request", "1")
		req.Header.Set("X-Agent-Intent", "craft")
		req.Header.Set("X-Agent-Runtime", "other")
		req.Header.Set("X-Agent-Type", "main")
		req.Header.Set("X-Agent-Core", "agent-cli")
		req.Header.Set("X-Feature-Module", "cli_local")
		req.Header.Set("X-Agent-Purpose", "conversation")
		req.Header.Set("x-stainless-arch", "x64")
		req.Header.Set("x-stainless-lang", "js")
		req.Header.Set("x-stainless-os", "Linux")
		req.Header.Set("x-stainless-package-version", "7.39.0")
		req.Header.Set("x-stainless-retry-count", "0")
		req.Header.Set("x-stainless-runtime", "node")
		req.Header.Set("x-stainless-runtime-version", "v24.21.0")
		if account.AccessToken != "" {
			req.Header.Set("Authorization", "Bearer "+account.AccessToken)
		}
		if account.UID != "" {
			req.Header.Set("X-User-Id", account.UID)
		}
		if account.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", account.EnterpriseID)
			req.Header.Set("X-Tenant-Id", account.EnterpriseID)
		}
		if account.Domain != "" {
			req.Header.Set("X-Domain", account.Domain)
		}
		return req, nil
	}

	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", userAgentIntlCLI)
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	req.Header.Set("X-Client-ID", "codebuddy-cli")
	req.Header.Set("X-Client-Version", intlCLIVersion)
	if token, err := credential.NormalizeDeviceToken(account.DeviceToken); err != nil {
		return nil, err
	} else if token != "" {
		req.Header.Set("X-Device-Token", token)
	}
	if account.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+account.AccessToken)
	} else {
		req.Header.Set("X-No-Authorization", "1")
	}
	if account.UID != "" {
		req.Header.Set("X-User-Id", account.UID)
	} else {
		req.Header.Set("X-No-User-Id", "1")
	}
	if account.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", account.EnterpriseID)
		req.Header.Set("X-Tenant-Id", account.EnterpriseID)
	} else {
		req.Header.Set("X-No-Enterprise-Id", "1")
	}
	if account.Domain != "" {
		req.Header.Set("X-Domain", account.Domain)
	} else {
		req.Header.Set("X-No-Department-Info", "1")
	}
	return req, nil
}

func endpointOrigin(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func normalizeToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	return normalizeToolChoiceWithOptions(raw, false)
}

func normalizeToolChoiceWithOptions(raw json.RawMessage, downgradeForced bool) (json.RawMessage, error) {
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
		if downgradeForced {
			return json.RawMessage(`"required"`), nil
		}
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
	type rawModel struct {
		ID                 string `json:"id"`
		Name               string `json:"name"`
		MaxInputTokens     int64  `json:"maxInputTokens"`
		MaxOutputTokens    int64  `json:"maxOutputTokens"`
		SupportsImages     *bool  `json:"supportsImages"`
		DisabledMultimodal *bool  `json:"disabledMultimodal"`
		SupportsReasoning  *bool  `json:"supportsReasoning"`
		SupportsToolCall   *bool  `json:"supportsToolCall"`
	}
	var wrapper struct {
		Models []rawModel `json:"models"`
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
		var direct []rawModel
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
		var supportsImages *bool
		if item.DisabledMultimodal != nil && *item.DisabledMultimodal {
			v := false
			supportsImages = &v
		} else if item.SupportsImages != nil {
			v := *item.SupportsImages
			supportsImages = &v
		}
		var supportsReasoning *bool
		if item.SupportsReasoning != nil {
			v := *item.SupportsReasoning
			supportsReasoning = &v
		}
		var supportsToolCall *bool
		if item.SupportsToolCall != nil {
			v := *item.SupportsToolCall
			supportsToolCall = &v
		}
		models = append(models, Model{
			ID:                id,
			Name:              strings.TrimSpace(item.Name),
			MaxInputTokens:    item.MaxInputTokens,
			MaxOutputTokens:   item.MaxOutputTokens,
			SupportsImages:    supportsImages,
			SupportsReasoning: supportsReasoning,
			SupportsToolCall:  supportsToolCall,
		})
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
		Code  json.RawMessage `json:"code"`
		Msg   string          `json:"msg"`
		Error *struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &envelope)
	message := envelope.Msg
	code := parseErrorCode(envelope.Code)
	if envelope.Error != nil {
		if envelope.Error.Message != "" {
			message = envelope.Error.Message
		}
		if nestedCode := parseErrorCode(envelope.Error.Code); nestedCode != 0 {
			code = nestedCode
		}
	}
	return &UpstreamError{StatusCode: resp.StatusCode, Code: code, Message: message, RetryAfter: resp.Header.Get("Retry-After")}
}

func parseErrorCode(raw json.RawMessage) int {
	if isJSONNull(raw) {
		return 0
	}
	var number int
	if json.Unmarshal(raw, &number) == nil {
		return number
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := strconv.Atoi(strings.TrimSpace(text)); err == nil {
			return parsed
		}
	}
	return 0
}

func decodeEnvelope(raw []byte) (json.RawMessage, int, string, error) {
	var envelope struct {
		Code json.RawMessage `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, 0, "", fmt.Errorf("invalid upstream envelope: %w", err)
	}
	code := parseErrorCode(envelope.Code)
	if code != 0 {
		if code == 11217 {
			return nil, code, envelope.Msg, ErrLoginPending
		}
		return nil, code, envelope.Msg, &UpstreamError{Code: code, Message: envelope.Msg}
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
