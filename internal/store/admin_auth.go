package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrAdminAlreadyInitialized = errors.New("administrator is already initialized")

// migrateAdminAuth 创建唯一的管理员凭据记录及持久化会话表。
func migrateAdminAuth(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS admin_auth (
		id INTEGER PRIMARY KEY CHECK(id = 1),
		password_hash BLOB NOT NULL
	);
	CREATE TABLE IF NOT EXISTS admin_sessions (
		token_hash BLOB PRIMARY KEY,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS admin_sessions_expires ON admin_sessions(expires_at);`)
	return err
}

// AdminInitialized 检查管理员账户是否已创建。
func (s *Store) AdminInitialized(ctx context.Context) (bool, error) {
	var initialized bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM admin_auth WHERE id=1)").Scan(&initialized)
	return initialized, err
}

// InitializeAdmin 原子写入首次设置的管理员密码哈希。
func (s *Store) InitializeAdmin(ctx context.Context, passwordHash []byte) error {
	if len(passwordHash) == 0 {
		return errors.New("empty administrator password hash")
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO admin_auth(id,password_hash) VALUES(1,?)", passwordHash)
	if err != nil {
		if initialized, checkErr := s.AdminInitialized(ctx); checkErr == nil && initialized {
			return ErrAdminAlreadyInitialized
		}
		return err
	}
	return nil
}

// AdminPasswordHash retrieves the administrator password hash, if initialized.
func (s *Store) AdminPasswordHash(ctx context.Context) ([]byte, bool, error) {
	var hash []byte
	err := s.db.QueryRowContext(ctx, "SELECT password_hash FROM admin_auth WHERE id=1").Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return hash, true, nil
}

// PruneExpiredAdminSessions 清理已过期的管理员会话哈希。
func (s *Store) PruneExpiredAdminSessions(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at <= ?`, now.Unix())
	return err
}

// ListActiveAdminSessions 读取尚未过期的管理员会话哈希及过期时间。
func (s *Store) ListActiveAdminSessions(ctx context.Context, now time.Time) (map[[32]byte]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT token_hash, expires_at FROM admin_sessions WHERE expires_at > ?`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[[32]byte]time.Time)
	for rows.Next() {
		var raw []byte
		var exp int64
		if err := rows.Scan(&raw, &exp); err != nil {
			return nil, err
		}
		if len(raw) != 32 {
			continue
		}
		var hash [32]byte
		copy(hash[:], raw)
		out[hash] = time.Unix(exp, 0)
	}
	return out, rows.Err()
}

// SaveAdminSession 持久化单条管理员会话哈希（不存明文令牌）。
func (s *Store) SaveAdminSession(ctx context.Context, hash [32]byte, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin_sessions(token_hash,expires_at) VALUES(?,?) ON CONFLICT(token_hash) DO UPDATE SET expires_at=excluded.expires_at`, hash[:], expires.Unix())
	return err
}

// DeleteAdminSession 删除指定管理员会话哈希。
func (s *Store) DeleteAdminSession(ctx context.Context, hash [32]byte) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?`, hash[:])
	return err
}
