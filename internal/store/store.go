package store

import (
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
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	_ "modernc.org/sqlite"
)

type Store struct {
	db  *sql.DB
	key []byte
}

type APIKey struct {
	ID        string    `json:"id"`
	Prefix    string    `json:"prefix"`
	Note      string    `json:"note,omitempty"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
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

func (s *Store) SaveAccount(c credential.Credential) error {
	if err := credential.Validate(c); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sealedCurrent []byte
	var enabled bool
	var proxyID string
	err = tx.QueryRow("SELECT sealed_credential,enabled,proxy_id FROM accounts WHERE id=?", c.ID).Scan(&sealedCurrent, &enabled, &proxyID)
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
	_, err = tx.Exec(`INSERT INTO accounts(id,region,uid,domain,nickname,enabled,proxy_id,sealed_credential,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET region=excluded.region,uid=excluded.uid,domain=excluded.domain,nickname=excluded.nickname,sealed_credential=excluded.sealed_credential,updated_at=excluded.updated_at`,
		c.ID, c.Region, c.UID, c.Domain, c.Nickname, c.Enabled, c.ProxyID, sealed, c.CreatedAt.Unix(), c.UpdatedAt.Unix())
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
	return tx.Commit()
}

func (s *Store) ListAccounts() ([]credential.Credential, error) {
	rows, err := s.db.Query("SELECT sealed_credential,enabled,proxy_id FROM accounts ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make([]credential.Credential, 0, 1)
	for rows.Next() {
		var sealed []byte
		var enabled bool
		var proxyID string
		if err := rows.Scan(&sealed, &enabled, &proxyID); err != nil {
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
		c.Enabled, c.ProxyID = enabled, proxyID
		accounts = append(accounts, c)
	}
	return accounts, rows.Err()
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
	var proxyID string
	if err := tx.QueryRow("SELECT sealed_credential,enabled,proxy_id FROM accounts WHERE id=?", expected.ID).Scan(&sealedCurrent, &enabled, &proxyID); err != nil {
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
	current.Enabled, current.ProxyID = enabled, proxyID
	if current.AccessToken != expected.AccessToken || current.RefreshToken != expected.RefreshToken {
		return current, nil
	}
	refreshed.Enabled, refreshed.ProxyID = current.Enabled, current.ProxyID
	refreshed.Note = current.Note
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
	return refreshed, nil
}

func (s *Store) GetAccount(id string) (credential.Credential, error) {
	var sealed []byte
	var enabled bool
	var proxyID string
	if err := s.db.QueryRow("SELECT sealed_credential,enabled,proxy_id FROM accounts WHERE id=?", id).Scan(&sealed, &enabled, &proxyID); err != nil {
		return credential.Credential{}, err
	}
	plain, err := credential.Open(s.key, sealed)
	if err != nil {
		return credential.Credential{}, fmt.Errorf("decrypt stored account: %w", err)
	}
	var account credential.Credential
	if err := json.Unmarshal(plain, &account); err != nil {
		return credential.Credential{}, fmt.Errorf("decode stored account: %w", err)
	}
	account.Enabled, account.ProxyID = enabled, proxyID
	return account, nil
}

func (s *Store) DeleteAccount(id string) error {
	_, err := s.db.Exec("DELETE FROM accounts WHERE id=?", id)
	return err
}

func (s *Store) CreateAPIKey(note string) (APIKey, string, error) {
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
	_, err := s.db.Exec("INSERT INTO api_keys(id,prefix,key_hash,note,enabled,created_at) VALUES(?,?,?,?,1,?)", id, prefix, hash[:], strings.TrimSpace(note), now.Unix())
	if err != nil {
		return APIKey{}, "", err
	}
	return APIKey{ID: id, Prefix: prefix, Note: strings.TrimSpace(note), Enabled: true, CreatedAt: now}, key, nil
}

func (s *Store) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.db.Query("SELECT id,prefix,note,enabled,created_at FROM api_keys ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]APIKey, 0)
	for rows.Next() {
		var key APIKey
		var enabled int
		var created int64
		if err := rows.Scan(&key.ID, &key.Prefix, &key.Note, &enabled, &created); err != nil {
			return nil, err
		}
		key.Enabled, key.CreatedAt = enabled != 0, time.Unix(created, 0).UTC()
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (s *Store) AuthenticatedAPIKey(value string) (string, bool, error) {
	if len(value) < 11 || !strings.HasPrefix(value, "gw_") {
		return "", false, nil
	}
	want := sha256.Sum256([]byte(value))
	rows, err := s.db.Query("SELECT id,key_hash FROM api_keys WHERE prefix=? AND enabled=1", value[:11])
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var got []byte
		if err := rows.Scan(&id, &got); err != nil {
			return "", false, err
		}
		if len(got) == len(want) && subtle.ConstantTimeCompare(got, want[:]) == 1 {
			return id, true, nil
		}
	}
	return "", false, rows.Err()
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
	return nil
}

func (s *Store) DeleteAPIKey(id string) error {
	_, err := s.db.Exec("DELETE FROM api_keys WHERE id=?", id)
	return err
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
