package store

import (
	"database/sql"
	"errors"
)

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > 4 {
		return errors.New("数据库版本高于程序支持的版本，禁止降级启动")
	}
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS accounts (
 id TEXT PRIMARY KEY, region TEXT NOT NULL, uid TEXT NOT NULL DEFAULT '', domain TEXT NOT NULL DEFAULT '',
 nickname TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN(0,1)),
 sealed_credential BLOB NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_keys (
 id TEXT PRIMARY KEY,prefix TEXT NOT NULL,key_hash BLOB NOT NULL UNIQUE,note TEXT NOT NULL DEFAULT '',
 enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN(0,1)),created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS api_keys_prefix_enabled ON api_keys(prefix,enabled);`)
	if err != nil {
		return err
	}
	// 兼容 Phase 1 未记录 user_version 的数据库，避免覆盖已有密文。
	if version < 2 {
		if _, err := tx.Exec(`ALTER TABLE accounts ADD COLUMN proxy_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if version < 4 {
		for _, stmt := range []string{
			`ALTER TABLE accounts ADD COLUMN account_group TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE accounts ADD COLUMN tags TEXT NOT NULL DEFAULT '[]'`,
			`ALTER TABLE api_keys ADD COLUMN allowed_regions TEXT NOT NULL DEFAULT '[]'`,
			`ALTER TABLE api_keys ADD COLUMN allowed_groups TEXT NOT NULL DEFAULT '[]'`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS gateway_settings(id INTEGER PRIMARY KEY CHECK(id=1),value BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS outbound_proxies(id TEXT PRIMARY KEY,name TEXT NOT NULL,sealed_url BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS model_rules(id TEXT PRIMARY KEY,enabled INTEGER NOT NULL DEFAULT 1,alias TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX IF NOT EXISTS model_alias_unique ON model_rules(alias) WHERE alias<>'';
CREATE TABLE IF NOT EXISTS account_state(
 account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
 status TEXT NOT NULL DEFAULT 'Active',last_error TEXT NOT NULL DEFAULT '',ready_at INTEGER NOT NULL DEFAULT 0,
 last_refresh_at INTEGER NOT NULL DEFAULT 0,plan TEXT NOT NULL DEFAULT '',quota_remaining REAL,quota_total REAL,
 quota_unit TEXT NOT NULL DEFAULT '',quota_reset_at INTEGER NOT NULL DEFAULT 0,quota_updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO account_state(account_id) SELECT id FROM accounts;
CREATE TABLE IF NOT EXISTS account_checkins(
 account_id TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
 plan_day TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT '',attempts INTEGER NOT NULL DEFAULT 0,
 first_at INTEGER NOT NULL DEFAULT 0,retry_at INTEGER NOT NULL DEFAULT 0,retry_end INTEGER NOT NULL DEFAULT 0,
 last_at INTEGER NOT NULL DEFAULT 0,last_success_day TEXT NOT NULL DEFAULT '',credit REAL,
 streak_days INTEGER NOT NULL DEFAULT 0,welfare_day TEXT NOT NULL DEFAULT '',
 message TEXT NOT NULL DEFAULT '',updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO account_checkins(account_id) SELECT id FROM accounts;
PRAGMA user_version=4;`); err != nil {
		return err
	}
	if err := migrateAdminAuth(tx); err != nil {
		return err
	}
	if err := migrateRequestLogs(tx); err != nil {
		return err
	}
	return tx.Commit()
}
