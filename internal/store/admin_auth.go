package store

import (
	"context"
	"database/sql"
	"errors"
)

var ErrAdminAlreadyInitialized = errors.New("administrator is already initialized")

// migrateAdminAuth 创建唯一的管理员凭据记录。
func migrateAdminAuth(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS admin_auth (
		id INTEGER PRIMARY KEY CHECK(id = 1),
		password_hash BLOB NOT NULL
	)`)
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
