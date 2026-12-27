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

type loginSession struct {
	Login
	state  string
	client *http.Client
	mu     sync.Mutex
}

func (c *Client) StartLogin(ctx context.Context, region string) (Login, error) {
	c.mu.Lock()
	c.expireLoginsLocked(time.Now())
	tooMany := len(c.logins) >= 64
	c.mu.Unlock()
	if tooMany {
		return Login{}, errors.New("too many pending OAuth sessions")
	}
	base, err := c.base(region)
	if err != nil {
		return Login{}, err
	}
	platform := "CLI"
	if region == "intl" {
		platform = "workbuddy-ai"
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return Login{}, err
	}
	httpClient := &http.Client{Transport: c.HTTP.Transport, Jar: jar, Timeout: 30 * time.Second}
	body, err := json.Marshal(map[string]string{})
	if err != nil {
		return Login{}, err
	}
	endpoint := base + "/v2/plugin/auth/state?platform=" + url.QueryEscape(platform)
	resp, err := httpClient.Do(mustRequest(ctx, http.MethodPost, endpoint, body, c.UA))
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
	idRaw := make([]byte, 18)
	if _, err := rand.Read(idRaw); err != nil {
		return Login{}, err
	}
	ttl := 5 * time.Minute
	if region == "intl" {
		ttl = 15 * time.Minute
	}
	login := Login{ID: base64.RawURLEncoding.EncodeToString(idRaw), Region: region, AuthURL: result.AuthURL, ExpiresAt: time.Now().Add(ttl)}
	session := &loginSession{Login: login, state: result.State, client: httpClient}
	c.mu.Lock()
	c.expireLoginsLocked(time.Now())
	c.logins[login.ID] = session
	c.mu.Unlock()
	return login, nil
}

func (c *Client) PollLogin(ctx context.Context, id string) (*credential.Credential, bool, error) {
	c.mu.Lock()
	session := c.logins[id]
	c.mu.Unlock()
	if session == nil {
		return nil, false, errors.New("OAuth session not found or expired")
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if time.Now().After(session.ExpiresAt) {
		c.mu.Lock()
		delete(c.logins, id)
		c.mu.Unlock()
		return nil, false, errors.New("OAuth session expired")
	}
	base, err := c.base(session.Region)
	if err != nil {
		return nil, false, err
	}
	endpoint := base + "/v2/plugin/auth/token?state=" + url.QueryEscape(session.state)
	resp, err := session.client.Do(mustRequest(ctx, http.MethodGet, endpoint, nil, c.UA))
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
	}
	if err := json.Unmarshal(data, &token); err != nil || token.AccessToken == "" {
		return nil, false, errors.New("upstream returned an invalid OAuth token")
	}
	account := struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}{}
	accountURL := base + "/v2/plugin/login/account?state=" + url.QueryEscape(session.state)
	accountRequest, _ := http.NewRequestWithContext(ctx, http.MethodGet, accountURL, nil)
	accountRequest.Header.Set("Accept", "application/json")
	accountRequest.Header.Set("User-Agent", c.UA)
	accountRequest.Header.Set("Authorization", "Bearer "+token.AccessToken)
	if response, requestErr := session.client.Do(accountRequest); requestErr == nil {
		if accountRaw, readErr := readJSONResponse(response); readErr == nil {
			if accountData, _, _, decodeErr := decodeEnvelope(accountRaw); decodeErr == nil {
				_ = json.Unmarshal(accountData, &account)
			}
		}
	}
	credentialValue := credential.Credential{
		Region:       session.Region,
		UID:          account.UID,
		EnterpriseID: account.EnterpriseID,
		Nickname:     account.Nickname,
		Domain:       token.Domain,
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		Enabled:      true,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if token.ExpiresIn > 0 {
		credentialValue.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).Unix()
	}
	// ParseBatch centralizes stable IDs, region validation, and JWT claim fallback.
	serialized, _ := json.Marshal(credentialValue)
	parsed := credential.ParseBatch(serialized, session.Region)
	if len(parsed) != 1 || parsed[0].Credential == nil {
		return nil, false, errors.New("upstream credential could not be normalized")
	}
	c.mu.Lock()
	delete(c.logins, id)
	c.mu.Unlock()
	return parsed[0].Credential, false, nil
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
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", c.UA)
	request.Header.Set("X-Refresh-Token", old.RefreshToken)
	request.Header.Set("X-Auth-Refresh-Source", "plugin")
	if old.Domain != "" {
		request.Header.Set("X-Domain", old.Domain)
	}
	if old.UID != "" {
		request.Header.Set("X-User-Id", old.UID)
	}
	if old.EnterpriseID != "" {
		request.Header.Set("X-Enterprise-Id", old.EnterpriseID)
	}
	resp, err := c.HTTP.Do(request)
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
