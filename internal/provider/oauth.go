package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

type Login struct {
	ID        string    `json:"id"`
	Region    string    `json:"region"`
	AuthURL   string    `json:"auth_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

type LoginOptions struct {
	ForceLogin bool `json:"force_login,omitempty"`
}

type loginSession struct {
	Login
	state             string
	client            *http.Client
	mu                sync.Mutex
	consumed          bool
	pendingCredential *credential.Credential
}

// StartLogin initiates an upstream OAuth session using default options.
func (c *Client) StartLogin(ctx context.Context, region string) (Login, error) {
	return c.StartLoginWithOptions(ctx, region, LoginOptions{})
}

// StartLoginWithOptions initiates an upstream OAuth session with region-specific login options.
func (c *Client) StartLoginWithOptions(ctx context.Context, region string, opts LoginOptions) (Login, error) {
	c.mu.Lock()
	c.expireLoginsLocked(time.Now())
	if len(c.logins)+c.starting >= 64 {
		c.mu.Unlock()
		return Login{}, errors.New("too many pending OAuth sessions")
	}
	c.starting++
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.starting--; c.mu.Unlock() }()
	base, err := c.base(region)
	if err != nil {
		return Login{}, err
	}
	// 国内 CLI profile 已通过真实授权验证。
	platform := "CLI"
	if region == "intl" {
		platform = "workbuddy-ai"
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return Login{}, err
	}
	httpClient, err := c.httpClient(ctx)
	if err != nil {
		return Login{}, err
	}
	sessionClient := *httpClient
	sessionClient.Jar = jar
	sessionClient.Timeout = 30 * time.Second
	body, err := json.Marshal(map[string]string{})
	if err != nil {
		return Login{}, err
	}
	endpoint := base + "/v2/plugin/auth/state?platform=" + url.QueryEscape(platform)
	stateRequest := mustRequest(ctx, http.MethodPost, endpoint, body, loginUA(region))
	applyAuthBaseHeaders(stateRequest, region, base, true)
	resp, err := sessionClient.Do(stateRequest)
	if err != nil {
		return Login{}, err
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		return Login{}, err
	}
	data, _, _, err := decodeEnvelope(raw)
	if err != nil {
		return Login{}, err
	}
	var result struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &result); err != nil || result.State == "" || result.AuthURL == "" {
		return Login{}, errors.New("upstream returned an invalid OAuth state")
	}
	parsed, err := url.Parse(result.AuthURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return Login{}, errors.New("upstream returned a non-HTTPS authorization URL")
	}
	if region == "cn" {
		query := parsed.Query()
		changed := false
		if query.Get("version") == "" {
			query.Set("version", cnCLIVersion)
			changed = true
		}
		if opts.ForceLogin && query.Get("force_login") == "" {
			query.Set("force_login", "true")
			changed = true
		}
		if changed {
			parsed.RawQuery = query.Encode()
			result.AuthURL = parsed.String()
		}
	}
	idRaw := make([]byte, 18)
	if _, err := rand.Read(idRaw); err != nil {
		return Login{}, err
	}
	ttl := 15 * time.Minute
	login := Login{ID: base64.RawURLEncoding.EncodeToString(idRaw), Region: region, AuthURL: result.AuthURL, ExpiresAt: time.Now().Add(ttl)}
	session := &loginSession{Login: login, state: result.State, client: &sessionClient}
	c.mu.Lock()
	c.expireLoginsLocked(time.Now())
	c.logins[login.ID] = session
	c.mu.Unlock()
	return login, nil
}

// PollLogin checks the upstream OAuth session and immediately consumes it upon authorization.
func (c *Client) PollLogin(ctx context.Context, id string) (*credential.Credential, bool, error) {
	return c.pollLogin(ctx, id, true)
}

// StageLogin polls upstream authorization and holds the resolved credential pending explicit confirmation.
func (c *Client) StageLogin(ctx context.Context, id string) (*credential.Credential, bool, error) {
	return c.pollLogin(ctx, id, false)
}

// PeekPendingLogin returns the staged credential for confirmation without consuming the session yet.
func (c *Client) PeekPendingLogin(id string) (*credential.Credential, error) {
	c.mu.Lock()
	session := c.logins[id]
	c.mu.Unlock()
	if session == nil {
		return nil, errors.New("OAuth session not found or expired")
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.consumed {
		return nil, errors.New("OAuth session already consumed")
	}
	if time.Now().After(session.ExpiresAt) {
		c.mu.Lock()
		delete(c.logins, id)
		c.mu.Unlock()
		return nil, errors.New("OAuth session expired")
	}
	if session.pendingCredential == nil {
		return nil, ErrLoginPending
	}
	copyCred := *session.pendingCredential
	return &copyCred, nil
}

// CompleteLogin marks a staged OAuth session consumed after local persistence succeeds.
func (c *Client) CompleteLogin(id string) {
	c.mu.Lock()
	session := c.logins[id]
	delete(c.logins, id)
	c.mu.Unlock()
	if session != nil {
		session.mu.Lock()
		session.consumed = true
		session.pendingCredential = nil
		session.mu.Unlock()
	}
}

// CancelLogin discards an in-flight or staged OAuth session.
func (c *Client) CancelLogin(id string) bool {
	c.mu.Lock()
	session := c.logins[id]
	delete(c.logins, id)
	c.mu.Unlock()
	if session == nil {
		return false
	}
	session.mu.Lock()
	session.consumed = true
	session.pendingCredential = nil
	session.mu.Unlock()
	return true
}

func (c *Client) pollLogin(ctx context.Context, id string, consume bool) (*credential.Credential, bool, error) {
	c.mu.Lock()
	session := c.logins[id]
	c.mu.Unlock()
	if session == nil {
		return nil, false, errors.New("OAuth session not found or expired")
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.consumed {
		return nil, false, errors.New("OAuth session already consumed")
	}
	if time.Now().After(session.ExpiresAt) {
		c.mu.Lock()
		delete(c.logins, id)
		c.mu.Unlock()
		return nil, false, errors.New("OAuth session expired")
	}
	if session.pendingCredential != nil {
		copyCred := *session.pendingCredential
		if consume {
			session.consumed = true
			session.pendingCredential = nil
			c.mu.Lock()
			delete(c.logins, id)
			c.mu.Unlock()
		}
		return &copyCred, false, nil
	}
	base, err := c.base(session.Region)
	if err != nil {
		return nil, false, err
	}
	endpoint := base + "/v2/plugin/auth/token?state=" + url.QueryEscape(session.state)
	tokenRequest := mustRequest(ctx, http.MethodGet, endpoint, nil, loginUA(session.Region))
	applyAuthBaseHeaders(tokenRequest, session.Region, base, true)
	resp, err := session.client.Do(tokenRequest)
	if err != nil {
		return nil, false, err
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		var upstream *UpstreamError
		if errors.As(err, &upstream) && upstream.Code == 11217 {
			return nil, true, nil
		}
		return nil, false, err
	}
	data, _, _, err := decodeEnvelope(raw)
	if errors.Is(err, ErrLoginPending) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	var token struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
		EnterpriseID string `json:"enterpriseId"`
	}
	if err := json.Unmarshal(data, &token); err != nil {
		return nil, false, errors.New("upstream returned an invalid OAuth token")
	}
	if token.AccessToken == "" {
		return nil, true, nil
	}
	jwtClaims := extractJWTAccountClaims(token.AccessToken)
	account := struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}{}
	accountURL := base + "/v2/plugin/login/account?state=" + url.QueryEscape(session.state)
	accountRequest, _ := http.NewRequestWithContext(ctx, http.MethodGet, accountURL, nil)
	accountRequest.Header.Set("Accept", "application/json")
	accountRequest.Header.Set("User-Agent", loginUA(session.Region))
	applyAuthBaseHeaders(accountRequest, session.Region, base, false)
	accountRequest.Header.Set("Authorization", "Bearer "+token.AccessToken)
	effectiveDomain := firstNonEmpty(token.Domain, jwtClaims.Domain)
	if effectiveDomain != "" {
		accountRequest.Header.Set("X-Domain", effectiveDomain)
		if session.Region == "cn" {
			origin := "https://" + effectiveDomain
			accountRequest.Header.Set("Origin", origin)
			accountRequest.Header.Set("Referer", origin+"/")
		}
	}
	if jwtClaims.UID != "" {
		accountRequest.Header.Set("X-User-Id", jwtClaims.UID)
	}
	// login/account 接口在不同账号或登录渠道下可能返回 12151（未选择账号状态）或失败，
	// 但此时 accessToken JWT 通常已携带完整的 sub/nickname/iss，可作为兜底完成接入。
	var accountErr error
	response, requestErr := session.client.Do(accountRequest)
	if requestErr != nil {
		accountErr = requestErr
	} else {
		accountRaw, readErr := readJSONResponse(response)
		if readErr != nil {
			accountErr = readErr
		} else {
			accountData, _, _, decodeErr := decodeEnvelope(accountRaw)
			if decodeErr != nil {
				accountErr = decodeErr
			} else if err := json.Unmarshal(accountData, &account); err != nil || account.UID == "" {
				accountErr = errors.New("upstream returned an invalid account response")
			}
		}
	}
	uid := firstNonEmpty(account.UID, jwtClaims.UID)
	if uid == "" {
		var upstream *UpstreamError
		if errors.As(accountErr, &upstream) && upstream.Code == 12151 {
			return nil, true, nil
		}
		if accountErr != nil {
			return nil, false, accountErr
		}
		return nil, false, errors.New("upstream returned an invalid account response")
	}
	credentialValue := credential.Credential{
		Region:       session.Region,
		UID:          uid,
		EnterpriseID: firstNonEmpty(account.EnterpriseID, token.EnterpriseID, jwtClaims.EnterpriseID),
		Nickname:     firstNonEmpty(account.Nickname, jwtClaims.Nickname),
		Domain:       effectiveDomain,
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		Enabled:      true,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if token.ExpiresIn > 0 {
		credentialValue.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).Unix()
	} else if jwtClaims.ExpiresAt > 0 {
		credentialValue.ExpiresAt = jwtClaims.ExpiresAt
	}
	// ParseBatch centralizes stable IDs, region validation, and JWT claim fallback.
	serialized, _ := json.Marshal(credentialValue)
	parsed := credential.ParseBatch(serialized, session.Region)
	if len(parsed) != 1 || parsed[0].Credential == nil {
		return nil, false, errors.New("upstream credential could not be normalized")
	}
	credCopy := *parsed[0].Credential
	if consume {
		session.consumed = true
		session.pendingCredential = nil
		c.mu.Lock()
		delete(c.logins, id)
		c.mu.Unlock()
	} else {
		session.pendingCredential = &credCopy
	}
	return &credCopy, false, nil
}

func (c *Client) Refresh(ctx context.Context, old credential.Credential) (credential.Credential, error) {
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	if old.RefreshToken == "" {
		return credential.Credential{}, errors.New("credential has no refresh token")
	}
	base, err := c.base(old.Region)
	if err != nil {
		return credential.Credential{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/plugin/auth/token/refresh", bytes.NewReader([]byte("{}")))
	if err != nil {
		return credential.Credential{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/plain, */*")
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
	request.Header.Set("User-Agent", loginUA(old.Region))
	request.Header.Set("X-Refresh-Token", old.RefreshToken)
	request.Header.Set("X-Auth-Refresh-Source", "plugin")
	request.Header.Set("X-Product", "SaaS")
	if id, idErr := newHexUUID(); idErr == nil {
		request.Header.Set("X-Request-ID", id)
	}
	if old.Domain != "" {
		request.Header.Set("X-Domain", old.Domain)
	} else {
		request.Header.Set("X-Domain", mustHost(base))
	}
	if old.Region == "cn" {
		request.Header.Set("X-Client-Version", cnCLIVersion)
		request.Header.Set("X-Client-Platform", "linux")
		request.Header.Set("X-Client-Product", "CodeBuddy")
	} else {
		request.Header.Set("Origin", base)
		request.Header.Set("Referer", base+"/")
		request.Header.Set("X-IDE-Type", "WorkBuddy")
		request.Header.Set("X-IDE-Name", "WorkBuddy")
		request.Header.Set("X-IDE-Version", intlCatalogVersion)
	}
	if old.UID != "" {
		request.Header.Set("X-User-Id", old.UID)
	}
	if old.EnterpriseID != "" {
		request.Header.Set("X-Enterprise-Id", old.EnterpriseID)
		request.Header.Set("X-Tenant-Id", old.EnterpriseID)
	}
	httpClient, err := c.httpClient(ctx)
	if err != nil {
		return credential.Credential{}, err
	}
	resp, err := httpClient.Do(request)
	if err != nil {
		return credential.Credential{}, err
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		return credential.Credential{}, err
	}
	data, _, _, err := decodeEnvelope(raw)
	if err != nil {
		return credential.Credential{}, err
	}
	var token struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &token); err != nil || token.AccessToken == "" {
		return credential.Credential{}, errors.New("upstream returned an invalid refresh response")
	}
	updated := old
	updated.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		updated.RefreshToken = token.RefreshToken
	}
	if token.Domain != "" {
		updated.Domain = token.Domain
	}
	if token.ExpiresIn > 0 {
		updated.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).Unix()
	}
	updated.UpdatedAt = time.Now().UTC()
	return updated, nil
}

func loginUA(region string) string {
	if region == "intl" {
		return userAgentIntlCatalog
	}
	return userAgentCN
}

func applyAuthBaseHeaders(request *http.Request, region, base string, anonymous bool) {
	request.Header.Set("X-Requested-With", "XMLHttpRequest")
	request.Header.Set("X-Product", "SaaS")
	request.Header.Set("X-Domain", mustHost(base))
	if id, err := newHexUUID(); err == nil {
		request.Header.Set("X-Request-ID", id)
	}
	if region == "cn" {
		request.Header.Set("X-Client-Version", cnCLIVersion)
		request.Header.Set("X-Client-Platform", "linux")
		request.Header.Set("X-Client-Product", "CodeBuddy")
		if anonymous {
			request.Header.Set("X-No-Authorization", "true")
			request.Header.Set("X-No-User-Id", "true")
			request.Header.Set("X-No-Enterprise-Id", "true")
			request.Header.Set("X-No-Department-Info", "true")
		}
		return
	}
	request.Header.Set("Origin", base)
	request.Header.Set("Referer", base+"/")
	if anonymous {
		request.Header.Set("X-No-Authorization", "1")
	}
}

func mustHost(base string) string {
	parsed, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return parsed.Host
}

func mustRequest(ctx context.Context, method, endpoint string, body []byte, ua string) *http.Request {
	request, _ := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", ua)
	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func (c *Client) expireLoginsLocked(now time.Time) {
	for id, session := range c.logins {
		if now.After(session.ExpiresAt) {
			delete(c.logins, id)
		}
	}
}

type jwtAccountClaims struct {
	UID          string
	EnterpriseID string
	Nickname     string
	Domain       string
	ExpiresAt    int64
}

func extractJWTAccountClaims(accessToken string) jwtAccountClaims {
	parts := strings.Split(accessToken, ".")
	if len(parts) < 2 {
		return jwtAccountClaims{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtAccountClaims{}
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return jwtAccountClaims{}
	}
	out := jwtAccountClaims{}
	if sub, ok := claims["sub"].(string); ok {
		out.UID = strings.TrimSpace(sub)
	}
	for _, key := range []string{"enterprise_id", "enterpriseId"} {
		if value, ok := claims[key].(string); ok && strings.TrimSpace(value) != "" {
			out.EnterpriseID = strings.TrimSpace(value)
			break
		}
	}
	for _, key := range []string{"nickname", "preferred_username", "name", "email"} {
		if value, ok := claims[key].(string); ok && strings.TrimSpace(value) != "" {
			out.Nickname = strings.TrimSpace(value)
			break
		}
	}
	if iss, ok := claims["iss"].(string); ok {
		if parsed, err := url.Parse(iss); err == nil {
			out.Domain = parsed.Hostname()
		}
	}
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		out.ExpiresAt = int64(exp)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
