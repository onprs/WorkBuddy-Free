package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	_ "modernc.org/sqlite"
)

type Store struct {
	db  *sql.DB
	key []byte

	cacheMu        sync.Mutex
	accountLoadMu  sync.Mutex
	accountGen     uint64
	accountCache   atomic.Pointer[accountSnapshot]
	accountLoads   atomic.Uint64
	checkinLoadMu  sync.Mutex
	checkinGen     uint64
	checkinCache   atomic.Pointer[checkinSnapshot]
	checkinLoads   atomic.Uint64
	apiKeyLoadMu   sync.Mutex
	apiKeyGen      uint64
	apiKeyCache    atomic.Pointer[apiKeySnapshot]
	apiKeyLoads    atomic.Uint64
	proxyLoadMu    sync.Mutex
	proxyGen       uint64
	proxyCache     atomic.Pointer[proxySnapshot]
	proxyLoads     atomic.Uint64
}

type proxySnapshot struct {
	list []Proxy
	byID map[string]Proxy
}

type accountSnapshot struct {
	accounts []credential.Credential
	byID     map[string]credential.Credential
	states   map[string]AccountState
}

type checkinSnapshot struct {
	items map[string]AccountCheckin
}

type cachedAPIKey struct {
	id    string
	hash  []byte
	scope APIKeyScope
}

type apiKeySnapshot struct {
	byPrefix map[string][]cachedAPIKey
	byID     map[string]APIKeyScope
}

// APIKeyScope 描述 API Key 可访问的账号区域与分组/标签范围；空列表表示不限制。
type APIKeyScope struct {
	AllowedRegions []string `json:"allowed_regions,omitempty"`
	AllowedGroups  []string `json:"allowed_groups,omitempty"`
}

func (scope APIKeyScope) IsUnrestricted() bool {
	return len(scope.AllowedRegions) == 0 && len(scope.AllowedGroups) == 0
}

func (scope APIKeyScope) Allows(account credential.Credential) bool {
	if len(scope.AllowedRegions) > 0 {
		matched := false
		for _, region := range scope.AllowedRegions {
			if strings.EqualFold(region, account.Region) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(scope.AllowedGroups) > 0 {
		matched := false
		for _, allowed := range scope.AllowedGroups {
			if account.Group != "" && strings.EqualFold(allowed, account.Group) {
				matched = true
				break
			}
			for _, tag := range account.Tags {
				if strings.EqualFold(allowed, tag) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func cloneAPIKeyScope(scope APIKeyScope) APIKeyScope {
	var out APIKeyScope
	if len(scope.AllowedRegions) > 0 {
		out.AllowedRegions = append([]string(nil), scope.AllowedRegions...)
	}
	if len(scope.AllowedGroups) > 0 {
		out.AllowedGroups = append([]string(nil), scope.AllowedGroups...)
	}
	return out
}

func normalizeAllowedRegions(regions []string) ([]string, error) {
	if len(regions) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(regions))
	seen := make(map[string]struct{}, len(regions))
	for _, raw := range regions {
		r := strings.ToLower(strings.TrimSpace(raw))
		if r == "" {
			continue
		}
		if r != "cn" && r != "intl" {
			return nil, errors.New("允许区域仅支持 cn 或 intl")
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeAllowedGroups(groups []string) ([]string, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(groups))
	seen := make(map[string]struct{}, len(groups))
	for _, raw := range groups {
		g, err := credential.NormalizeGroup(raw)
		if err != nil {
			return nil, errors.New("允许分组格式无效")
		}
		if g == "" {
			continue
		}
		key := strings.ToLower(g)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, g)
		if len(out) > 32 {
			return nil, errors.New("允许分组数量不能超过 32 个")
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func marshalStringList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func unmarshalStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var items []string
	if json.Unmarshal([]byte(raw), &items) != nil || len(items) == 0 {
		return nil
	}
	return items
}

func cloneCredential(c credential.Credential) credential.Credential {
	if len(c.Tags) > 0 {
		c.Tags = append([]string(nil), c.Tags...)
	}
	return c
}

type APIKey struct {
	ID             string    `json:"id"`
	Prefix         string    `json:"prefix"`
	Note           string    `json:"note,omitempty"`
	AllowedRegions []string  `json:"allowed_regions,omitempty"`
	AllowedGroups  []string  `json:"allowed_groups,omitempty"`
	Enabled        bool      `json:"enabled"`
	CreatedAt      time.Time `json:"created_at"`
}

func Open(path string, encryptionKey []byte) (*Store, error) {
	if len(encryptionKey) != 32 {
		return nil, errors.New("SQLite credential encryption key must be 32 bytes")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, statement := range []string{"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000", "PRAGMA synchronous=NORMAL"} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("configure SQLite: %w", err)
		}
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate SQLite: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("secure SQLite file: %w", err)
	}
	return &Store{db: db, key: append([]byte(nil), encryptionKey...)}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) invalidateAccounts() {
	s.cacheMu.Lock()
	s.accountGen++
	s.accountCache.Store(nil)
	s.cacheMu.Unlock()
}

func (s *Store) invalidateCheckins() {
	s.cacheMu.Lock()
	s.checkinGen++
	s.checkinCache.Store(nil)
	s.cacheMu.Unlock()
}

func (s *Store) invalidateAPIKeys() {
	s.cacheMu.Lock()
	s.apiKeyGen++
	s.apiKeyCache.Store(nil)
	s.cacheMu.Unlock()
}

func (s *Store) invalidateProxies() {
	s.cacheMu.Lock()
	s.proxyGen++
	s.proxyCache.Store(nil)
	s.cacheMu.Unlock()
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneAccountState(st AccountState) AccountState {
	st.QuotaRemaining = cloneFloatPtr(st.QuotaRemaining)
	st.QuotaTotal = cloneFloatPtr(st.QuotaTotal)
	return st
}

func (s *Store) loadAccountSnapshot(ctx context.Context) (*accountSnapshot, error) {
	if snap := s.accountCache.Load(); snap != nil {
		return snap, nil
	}
	s.accountLoadMu.Lock()
	defer s.accountLoadMu.Unlock()
	if snap := s.accountCache.Load(); snap != nil {
		return snap, nil
	}
	s.cacheMu.Lock()
	gen := s.accountGen
	s.cacheMu.Unlock()

	accounts, err := s.queryAccounts(ctx)
	if err != nil {
		return nil, err
	}
	states, err := s.queryAccountStates(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]credential.Credential, len(accounts))
	for _, acc := range accounts {
		byID[acc.ID] = acc
	}
	snap := &accountSnapshot{accounts: accounts, byID: byID, states: states}
	s.accountLoads.Add(1)
	s.cacheMu.Lock()
	if s.accountGen == gen {
		s.accountCache.Store(snap)
	}
	s.cacheMu.Unlock()
	return snap, nil
}

func (s *Store) queryAccounts(ctx context.Context) ([]credential.Credential, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT sealed_credential,enabled,proxy_id,account_group,tags FROM accounts ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make([]credential.Credential, 0, 1)
	for rows.Next() {
		var sealed []byte
		var enabled bool
		var proxyID, group, tagsJSON string
		if err := rows.Scan(&sealed, &enabled, &proxyID, &group, &tagsJSON); err != nil {
			return nil, err
		}
		plain, err := credential.Open(s.key, sealed)
		if err != nil {
			return nil, fmt.Errorf("decrypt stored account: %w", err)
		}
		var c credential.Credential
		if err := json.Unmarshal(plain, &c); err != nil {
			return nil, fmt.Errorf("decode stored account: %w", err)
		}
		c.Enabled, c.ProxyID, c.Group, c.Tags = enabled, proxyID, group, unmarshalStringList(tagsJSON)
		accounts = append(accounts, c)
	}
	return accounts, rows.Err()
}

func (s *Store) loadAPIKeySnapshot() (*apiKeySnapshot, error) {
	if snap := s.apiKeyCache.Load(); snap != nil {
		return snap, nil
	}
	s.apiKeyLoadMu.Lock()
	defer s.apiKeyLoadMu.Unlock()
	if snap := s.apiKeyCache.Load(); snap != nil {
		return snap, nil
	}
	s.cacheMu.Lock()
	gen := s.apiKeyGen
	s.cacheMu.Unlock()

	rows, err := s.db.Query("SELECT id,prefix,key_hash,allowed_regions,allowed_groups FROM api_keys WHERE enabled=1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byPrefix := make(map[string][]cachedAPIKey)
	byID := make(map[string]APIKeyScope)
	for rows.Next() {
		var id, prefix, regionsJSON, groupsJSON string
		var got []byte
		if err := rows.Scan(&id, &prefix, &got, &regionsJSON, &groupsJSON); err != nil {
			return nil, err
		}
		hashCopy := append([]byte(nil), got...)
		scope := APIKeyScope{
			AllowedRegions: unmarshalStringList(regionsJSON),
			AllowedGroups:  unmarshalStringList(groupsJSON),
		}
		byPrefix[prefix] = append(byPrefix[prefix], cachedAPIKey{id: id, hash: hashCopy, scope: scope})
		byID[id] = scope
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &apiKeySnapshot{byPrefix: byPrefix, byID: byID}
	s.apiKeyLoads.Add(1)
	s.cacheMu.Lock()
	if s.apiKeyGen == gen {
		s.apiKeyCache.Store(snap)
	}
	s.cacheMu.Unlock()
	return snap, nil
}

func (s *Store) SaveAccount(c credential.Credential) error {
	if err := credential.Validate(c); err != nil {
		return err
	}
	group, err := credential.NormalizeGroup(c.Group)
	if err != nil {
		return err
	}
	tags, err := credential.NormalizeTags(c.Tags)
	if err != nil {
		return err
	}
	c.Group, c.Tags = group, tags
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sealedCurrent []byte
	var enabled bool
	var proxyID, existingGroup, existingTagsJSON string
	err = tx.QueryRow("SELECT sealed_credential,enabled,proxy_id,account_group,tags FROM accounts WHERE id=?", c.ID).Scan(&sealedCurrent, &enabled, &proxyID, &existingGroup, &existingTagsJSON)
	if err == nil {
		currentJSON, err := credential.Open(s.key, sealedCurrent)
		if err != nil {
			return err
		}
		var current credential.Credential
		if err := json.Unmarshal(currentJSON, &current); err != nil {
			return err
		}
		c.Enabled, c.ProxyID, c.CreatedAt = enabled, proxyID, current.CreatedAt
		if c.Note == "" {
			c.Note = current.Note
		}
		if c.Group == "" {
			c.Group = existingGroup
		}
		if len(c.Tags) == 0 {
			c.Tags = unmarshalStringList(existingTagsJSON)
		}
		if c.DeviceToken == "" {
			c.DeviceToken = current.DeviceToken
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	c.UpdatedAt = time.Now().UTC()
	plain, err := c.Marshal()
	if err != nil {
		return err
	}
	sealed, err := credential.Seal(s.key, plain)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO accounts(id,region,uid,domain,nickname,enabled,proxy_id,account_group,tags,sealed_credential,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET region=excluded.region,uid=excluded.uid,domain=excluded.domain,nickname=excluded.nickname,account_group=excluded.account_group,tags=excluded.tags,sealed_credential=excluded.sealed_credential,updated_at=excluded.updated_at`,
		c.ID, c.Region, c.UID, c.Domain, c.Nickname, c.Enabled, c.ProxyID, c.Group, marshalStringList(c.Tags), sealed, c.CreatedAt.Unix(), c.UpdatedAt.Unix())
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO account_state(account_id,status) VALUES(?,'Active') ON CONFLICT(account_id) DO UPDATE SET status='Active',last_error='',ready_at=0`, c.ID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO account_checkins(account_id) VALUES(?)`, c.ID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAccounts()
	s.invalidateCheckins()
	return nil
}

func (s *Store) ListAccounts() ([]credential.Credential, error) {
	snap, err := s.loadAccountSnapshot(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]credential.Credential, len(snap.accounts))
	for i, acc := range snap.accounts {
		out[i] = cloneCredential(acc)
	}
	return out, nil
}

func (s *Store) UpdateAccountCredential(expected, refreshed credential.Credential) (credential.Credential, error) {
	if err := credential.Validate(expected); err != nil {
		return credential.Credential{}, err
	}
	if err := credential.Validate(refreshed); err != nil {
		return credential.Credential{}, err
	}
	if expected.ID != refreshed.ID {
		return credential.Credential{}, errors.New("refreshed credential identity changed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return credential.Credential{}, err
	}
	defer tx.Rollback()
	var sealedCurrent []byte
	var enabled bool
	var proxyID, group, tagsJSON string
	if err := tx.QueryRow("SELECT sealed_credential,enabled,proxy_id,account_group,tags FROM accounts WHERE id=?", expected.ID).Scan(&sealedCurrent, &enabled, &proxyID, &group, &tagsJSON); err != nil {
		return credential.Credential{}, err
	}
	currentJSON, err := credential.Open(s.key, sealedCurrent)
	if err != nil {
		return credential.Credential{}, fmt.Errorf("decrypt stored account: %w", err)
	}
	var current credential.Credential
	if err := json.Unmarshal(currentJSON, &current); err != nil {
		return credential.Credential{}, fmt.Errorf("decode stored account: %w", err)
	}
	current.Enabled, current.ProxyID, current.Group, current.Tags = enabled, proxyID, group, unmarshalStringList(tagsJSON)
	if current.AccessToken != expected.AccessToken || current.RefreshToken != expected.RefreshToken {
		return current, nil
	}
	refreshed.Enabled, refreshed.ProxyID = current.Enabled, current.ProxyID
	refreshed.Note = current.Note
	refreshed.Group, refreshed.Tags = current.Group, append([]string(nil), current.Tags...)
	if refreshed.DeviceToken == "" {
		refreshed.DeviceToken = current.DeviceToken
	}
	refreshed.CreatedAt = current.CreatedAt
	refreshed.UpdatedAt = time.Now().UTC()
	plain, err := refreshed.Marshal()
	if err != nil {
		return credential.Credential{}, err
	}
	sealed, err := credential.Seal(s.key, plain)
	if err != nil {
		return credential.Credential{}, err
	}
	_, err = tx.Exec("UPDATE accounts SET region=?,uid=?,domain=?,nickname=?,enabled=?,sealed_credential=?,updated_at=? WHERE id=?",
		refreshed.Region, refreshed.UID, refreshed.Domain, refreshed.Nickname, boolInt(refreshed.Enabled), sealed, refreshed.UpdatedAt.Unix(), refreshed.ID)
	if err != nil {
		return credential.Credential{}, err
	}
	if err := tx.Commit(); err != nil {
		return credential.Credential{}, err
	}
	s.invalidateAccounts()
	return refreshed, nil
}

func (s *Store) GetAccount(id string) (credential.Credential, error) {
	snap, err := s.loadAccountSnapshot(context.Background())
	if err != nil {
		return credential.Credential{}, err
	}
	account, ok := snap.byID[id]
	if !ok {
		return credential.Credential{}, sql.ErrNoRows
	}
	return cloneCredential(account), nil
}

func (s *Store) DeleteAccount(id string) error {
	_, err := s.db.Exec("DELETE FROM accounts WHERE id=?", id)
	if err == nil {
		s.invalidateAccounts()
		s.invalidateCheckins()
	}
	return err
}

func (s *Store) CreateAPIKey(note string) (APIKey, string, error) {
	return s.CreateAPIKeyWithScope(note, APIKeyScope{})
}

func (s *Store) CreateAPIKeyWithScope(note string, scope APIKeyScope) (APIKey, string, error) {
	regions, err := normalizeAllowedRegions(scope.AllowedRegions)
	if err != nil {
		return APIKey{}, "", err
	}
	groups, err := normalizeAllowedGroups(scope.AllowedGroups)
	if err != nil {
		return APIKey{}, "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return APIKey{}, "", err
	}
	key := "gw_" + base64.RawURLEncoding.EncodeToString(raw)
	idBytes := make([]byte, 12)
	if _, err := rand.Read(idBytes); err != nil {
		return APIKey{}, "", err
	}
	id := "key_" + hex.EncodeToString(idBytes)
	prefix := key[:11]
	hash := sha256.Sum256([]byte(key))
	now := time.Now().UTC()
	trimmedNote := strings.TrimSpace(note)
	if len(trimmedNote) > 1024 {
		return APIKey{}, "", errors.New("API Key 备注过长")
	}
	_, err = s.db.Exec("INSERT INTO api_keys(id,prefix,key_hash,note,allowed_regions,allowed_groups,enabled,created_at) VALUES(?,?,?,?,?,?,1,?)",
		id, prefix, hash[:], trimmedNote, marshalStringList(regions), marshalStringList(groups), now.Unix())
	if err != nil {
		return APIKey{}, "", err
	}
	s.invalidateAPIKeys()
	return APIKey{ID: id, Prefix: prefix, Note: trimmedNote, AllowedRegions: regions, AllowedGroups: groups, Enabled: true, CreatedAt: now}, key, nil
}

func (s *Store) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.db.Query("SELECT id,prefix,note,allowed_regions,allowed_groups,enabled,created_at FROM api_keys ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]APIKey, 0)
	for rows.Next() {
		var key APIKey
		var regionsJSON, groupsJSON string
		var enabled int
		var created int64
		if err := rows.Scan(&key.ID, &key.Prefix, &key.Note, &regionsJSON, &groupsJSON, &enabled, &created); err != nil {
			return nil, err
		}
		key.AllowedRegions = unmarshalStringList(regionsJSON)
		key.AllowedGroups = unmarshalStringList(groupsJSON)
		key.Enabled, key.CreatedAt = enabled != 0, time.Unix(created, 0).UTC()
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// APIKeyScope 从内存快照读取指定密钥的账号隔离范围；静态环境变量密钥与空 keyID 默认不限制。
func (s *Store) APIKeyScope(keyID string) APIKeyScope {
	if keyID == "" || keyID == "environment" {
		return APIKeyScope{}
	}
	snap, err := s.loadAPIKeySnapshot()
	if err != nil {
		return APIKeyScope{}
	}
	return cloneAPIKeyScope(snap.byID[keyID])
}

type APIKeyPatch struct {
	Enabled        *bool     `json:"enabled,omitempty"`
	Note           *string   `json:"note,omitempty"`
	AllowedRegions *[]string `json:"allowed_regions,omitempty"`
	AllowedGroups  *[]string `json:"allowed_groups,omitempty"`
}

func (s *Store) PatchAPIKey(ctx context.Context, id string, patch APIKeyPatch) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var note, regionsJSON, groupsJSON string
	var enabled int
	if err := tx.QueryRowContext(ctx, `SELECT note,allowed_regions,allowed_groups,enabled FROM api_keys WHERE id=?`, id).Scan(&note, &regionsJSON, &groupsJSON, &enabled); err != nil {
		return err
	}
	if patch.Note != nil {
		trimmed := strings.TrimSpace(*patch.Note)
		if len(trimmed) > 1024 {
			return errors.New("API Key 备注过长")
		}
		note = trimmed
	}
	if patch.Enabled != nil {
		enabled = boolInt(*patch.Enabled)
	}
	if patch.AllowedRegions != nil {
		regions, err := normalizeAllowedRegions(*patch.AllowedRegions)
		if err != nil {
			return err
		}
		regionsJSON = marshalStringList(regions)
	}
	if patch.AllowedGroups != nil {
		groups, err := normalizeAllowedGroups(*patch.AllowedGroups)
		if err != nil {
			return err
		}
		groupsJSON = marshalStringList(groups)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET note=?,allowed_regions=?,allowed_groups=?,enabled=? WHERE id=?`, note, regionsJSON, groupsJSON, enabled, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAPIKeys()
	return nil
}

func (s *Store) AuthenticatedAPIKey(value string) (string, bool, error) {
	if len(value) < 11 || !strings.HasPrefix(value, "gw_") {
		return "", false, nil
	}
	snap, err := s.loadAPIKeySnapshot()
	if err != nil {
		return "", false, err
	}
	entries := snap.byPrefix[value[:11]]
	if len(entries) == 0 {
		return "", false, nil
	}
	want := sha256.Sum256([]byte(value))
	for _, entry := range entries {
		if len(entry.hash) == len(want) && subtle.ConstantTimeCompare(entry.hash, want[:]) == 1 {
			return entry.id, true, nil
		}
	}
	return "", false, nil
}

func (s *Store) ValidAPIKey(value string) (bool, error) {
	_, valid, err := s.AuthenticatedAPIKey(value)
	return valid, err
}

func (s *Store) SetAPIKeyEnabled(id string, enabled bool) error {
	result, err := s.db.Exec("UPDATE api_keys SET enabled=? WHERE id=?", boolInt(enabled), id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	s.invalidateAPIKeys()
	return nil
}

func (s *Store) DeleteAPIKey(id string) error {
	_, err := s.db.Exec("DELETE FROM api_keys WHERE id=?", id)
	if err == nil {
		s.invalidateAPIKeys()
	}
	return err
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
