package credential

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

var ErrInvalidCredential = errors.New("credential is missing a valid access token")
var ErrInvalidDeviceToken = errors.New("device token must be single-line visible ASCII and at most 131072 bytes")
var ErrInvalidGroup = errors.New("account group must be at most 64 bytes and contain no commas or control characters")
var ErrInvalidTags = errors.New("account tags must contain at most 16 items, each at most 64 bytes with no commas or control characters")

const (
	MaxDeviceTokenBytes = 131072
	MaxGroupBytes       = 64
	MaxTagCount         = 16
)

// NormalizeGroup 规范化并校验账号分组名；空值表示未分组。
func NormalizeGroup(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > MaxGroupBytes || hasForbiddenLabelRune(value) {
		return "", ErrInvalidGroup
	}
	return value, nil
}

// NormalizeTags 规范化、去重并校验账号标签列表。
func NormalizeTags(tags []string) ([]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, raw := range tags {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if len(item) > MaxGroupBytes || hasForbiddenLabelRune(item) {
			return nil, ErrInvalidTags
		}
		key := strings.ToLower(item)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
		if len(out) > MaxTagCount {
			return nil, ErrInvalidTags
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func hasForbiddenLabelRune(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == ',' {
			return true
		}
	}
	return false
}

// NormalizeDeviceToken 校验并裁剪真实桌面端 X-Device-Token；空值表示未提供。
func NormalizeDeviceToken(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > MaxDeviceTokenBytes {
		return "", ErrInvalidDeviceToken
	}
	for i := range len(value) {
		if value[i] < 0x21 || value[i] > 0x7e {
			return "", ErrInvalidDeviceToken
		}
	}
	return value, nil
}

type Credential struct {
	ID           string    `json:"id"`
	Region       string    `json:"region"`
	UID          string    `json:"uid,omitempty"`
	EnterpriseID string    `json:"enterprise_id,omitempty"`
	Nickname     string    `json:"nickname,omitempty"`
	Domain       string    `json:"domain,omitempty"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	DeviceToken  string    `json:"device_token,omitempty"`
	ExpiresAt    int64     `json:"expires_at,omitempty"`
	Note         string    `json:"note,omitempty"`
	Group        string    `json:"group,omitempty"`
	Tags         []string  `json:"tags,omitempty"`
	ProxyID      string    `json:"proxy_id,omitempty"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Metadata struct {
	ID             string    `json:"id"`
	Region         string    `json:"region"`
	UID            string    `json:"uid,omitempty"`
	EnterpriseID   string    `json:"enterprise_id,omitempty"`
	Nickname       string    `json:"nickname,omitempty"`
	Domain         string    `json:"domain,omitempty"`
	AccessToken    string    `json:"access_token"`
	HasRefresh     bool      `json:"has_refresh_token"`
	HasDeviceToken bool      `json:"has_device_token"`
	ExpiresAt      int64     `json:"expires_at,omitempty"`
	Enabled        bool      `json:"enabled"`
	Note           string    `json:"note,omitempty"`
	Group          string    `json:"group,omitempty"`
	Tags           []string  `json:"tags,omitempty"`
	ProxyID        string    `json:"proxy_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (c Credential) Public() Metadata {
	var tags []string
	if len(c.Tags) > 0 {
		tags = append([]string(nil), c.Tags...)
	}
	return Metadata{ID: c.ID, Region: c.Region, UID: c.UID, EnterpriseID: c.EnterpriseID,
		Nickname: c.Nickname, Domain: c.Domain, AccessToken: mask(c.AccessToken),
		HasRefresh: c.RefreshToken != "", HasDeviceToken: c.DeviceToken != "", ExpiresAt: c.ExpiresAt, Enabled: c.Enabled,
		Note: c.Note, Group: c.Group, Tags: tags, ProxyID: c.ProxyID, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
}

func mask(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 8 {
		return "********"
	}
	return token[:4] + "..." + token[len(token)-4:]
}

func (c Credential) Marshal() ([]byte, error) { return json.Marshal(c) }

func Seal(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, []byte("workbuddy-gateway/credential/v1")), nil
}

func Open(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, errors.New("encrypted credential is truncated")
	}
	nonce, sealed := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, sealed, []byte("workbuddy-gateway/credential/v1"))
}

// ParseBatch accepts a credential object, an array, or a versioned/legacy bundle.
// Each item is validated independently so callers can preserve successful items.
func ParseBatch(raw []byte, defaultRegion string) []ImportResult {
	var top any
	if err := json.Unmarshal(raw, &top); err != nil {
		return []ImportResult{{Index: 1, Error: "invalid JSON"}}
	}
	items := []any{top}
	if object, ok := top.(map[string]any); ok {
		if accounts, exists := object["accounts"]; exists {
			if list, ok := accounts.([]any); ok {
				items = list
			} else {
				return []ImportResult{{Index: 1, Error: "accounts must be an array"}}
			}
		}
	} else if list, ok := top.([]any); ok {
		items = list
	} else {
		return []ImportResult{{Index: 1, Error: "credential must be an object or array"}}
	}
	if len(items) == 0 {
		return []ImportResult{{Index: 1, Error: "no credential records"}}
	}
	results := make([]ImportResult, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, item := range items {
		c, err := parseOne(item, defaultRegion)
		if err != nil {
			results = append(results, ImportResult{Index: i + 1, Error: err.Error()})
			continue
		}
		if _, ok := seen[c.ID]; ok {
			results = append(results, ImportResult{Index: i + 1, Error: "duplicate account in request"})
			continue
		}
		seen[c.ID] = struct{}{}
		results = append(results, ImportResult{Index: i + 1, Credential: &c})
	}
	return results
}

type ImportResult struct {
	Index      int         `json:"index"`
	Credential *Credential `json:"-"`
	Error      string      `json:"error,omitempty"`
}

func parseOne(value any, defaultRegion string) (Credential, error) {
	root, ok := value.(map[string]any)
	if !ok {
		return Credential{}, errors.New("credential record must be an object")
	}
	auth, _ := root["auth"].(map[string]any)
	account, _ := root["account"].(map[string]any)
	access := firstString(auth, "accessToken", "access_token")
	if access == "" {
		access = firstString(root, "accessToken", "access_token")
	}
	if access == "" {
		return Credential{}, ErrInvalidCredential
	}
	c := Credential{
		AccessToken:  access,
		RefreshToken: firstString(auth, "refreshToken", "refresh_token"),
		UID:          firstString(account, "uid", "sub"),
		EnterpriseID: firstString(account, "enterpriseId", "enterprise_id"),
		Nickname:     firstString(account, "nickname", "name"),
		Domain:       firstString(auth, "domain"),
		Note:         firstString(root, "note", "remark"),
		Enabled:      true,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if rawGroup := firstString(root, "group", "account_group"); rawGroup != "" {
		group, err := NormalizeGroup(rawGroup)
		if err != nil {
			return Credential{}, err
		}
		c.Group = group
	}
	if rawTags, ok := root["tags"].([]any); ok && len(rawTags) > 0 {
		list := make([]string, 0, len(rawTags))
		for _, item := range rawTags {
			if s, ok := item.(string); ok {
				list = append(list, s)
			}
		}
		tags, err := NormalizeTags(list)
		if err != nil {
			return Credential{}, err
		}
		c.Tags = tags
	}
	deviceToken := firstString(auth, "deviceToken", "device_token")
	if deviceToken == "" {
		deviceToken = firstString(root, "deviceToken", "device_token")
	}
	deviceToken, err := NormalizeDeviceToken(deviceToken)
	if err != nil {
		return Credential{}, err
	}
	c.DeviceToken = deviceToken
	if c.RefreshToken == "" {
		c.RefreshToken = firstString(root, "refreshToken", "refresh_token")
	}
	if c.UID == "" {
		c.UID = firstString(root, "uid", "sub")
	}
	if c.EnterpriseID == "" {
		c.EnterpriseID = firstString(root, "enterpriseId", "enterprise_id")
	}
	if c.Nickname == "" {
		c.Nickname = firstString(root, "nickname", "name")
	}
	if c.Domain == "" {
		c.Domain = firstString(root, "domain")
	}
	c.ExpiresAt = firstInt64(auth, "expiresAt", "expires_at")
	if c.ExpiresAt == 0 {
		c.ExpiresAt = firstInt64(root, "expiresAt", "expires_at")
	}
	if c.ExpiresAt == 0 {
		if seconds := firstInt64(auth, "expiresIn", "expires_in"); seconds > 0 && seconds <= math.MaxInt64-time.Now().Unix() {
			c.ExpiresAt = time.Now().Unix() + seconds
		}
	}
	if c.ExpiresAt == 0 {
		if seconds := firstInt64(root, "expiresIn", "expires_in"); seconds > 0 && seconds <= math.MaxInt64-time.Now().Unix() {
			c.ExpiresAt = time.Now().Unix() + seconds
		}
	}
	fillJWTMetadata(&c)
	c.Region = normalizeRegion(firstString(root, "region", "edition"))
	if c.Region == "" {
		c.Region = inferRegion(c.Domain)
	}
	if c.Region == "" {
		c.Region = normalizeRegion(defaultRegion)
	}
	if c.Region == "" {
		return Credential{}, errors.New("region must be cn or intl")
	}
	if c.UID == "" {
		h := sha256.Sum256([]byte(c.AccessToken))
		c.ID = c.Region + ":token:" + hex.EncodeToString(h[:12])
	} else {
		c.ID = c.Region + ":" + c.UID
	}
	return c, nil
}

func firstString(object map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := object[name].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstInt64(object map[string]any, names ...string) int64 {
	for _, name := range names {
		if value, ok := object[name].(float64); ok && value > 0 && value <= math.MaxInt64 {
			return int64(value)
		}
	}
	return 0
}

func normalizeRegion(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "cn", "china", "internal", "www.codebuddy.cn", "copilot.tencent.com":
		return "cn"
	case "intl", "global", "international", "www.codebuddy.ai", "www.workbuddy.ai":
		return "intl"
	default:
		return ""
	}
}

func inferRegion(domain string) string {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if parsed, err := url.Parse("//" + domain); err == nil {
		domain = parsed.Hostname()
	}
	if domain == "copilot.tencent.com" || strings.HasSuffix(domain, ".codebuddy.cn") {
		return "cn"
	}
	if domain == "www.codebuddy.ai" || strings.HasSuffix(domain, ".codebuddy.ai") || domain == "workbuddy.ai" || strings.HasSuffix(domain, ".workbuddy.ai") {
		return "intl"
	}
	return ""
}

func fillJWTMetadata(c *Credential) {
	parts := strings.Split(c.AccessToken, ".")
	if len(parts) < 2 {
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return
	}
	if c.UID == "" {
		c.UID, _ = claims["sub"].(string)
	}
	if c.Nickname == "" {
		c.Nickname, _ = claims["nickname"].(string)
	}
	if c.Domain == "" {
		if iss, ok := claims["iss"].(string); ok {
			if parsed, err := url.Parse(iss); err == nil {
				c.Domain = parsed.Hostname()
			}
		}
	}
	if c.ExpiresAt == 0 {
		c.ExpiresAt = firstInt64(claims, "exp")
	}
}

func Validate(c Credential) error {
	if c.AccessToken == "" {
		return ErrInvalidCredential
	}
	if c.DeviceToken != "" {
		token, err := NormalizeDeviceToken(c.DeviceToken)
		if err != nil || token != c.DeviceToken {
			return ErrInvalidDeviceToken
		}
	}
	if c.Group != "" {
		if _, err := NormalizeGroup(c.Group); err != nil {
			return err
		}
	}
	if len(c.Tags) > 0 {
		if _, err := NormalizeTags(c.Tags); err != nil {
			return err
		}
	}
	if c.Region != "cn" && c.Region != "intl" {
		return fmt.Errorf("invalid region %q", c.Region)
	}
	if c.ID == "" {
		return errors.New("credential id is missing")
	}
	return nil
}
