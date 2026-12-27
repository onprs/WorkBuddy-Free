package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type Settings struct {
	Strategy               string `json:"strategy"`
	GlobalConcurrency      int    `json:"global_concurrency"`
	AccountConcurrency     int    `json:"account_concurrency"`
	RequestTimeoutSeconds  int    `json:"request_timeout_seconds"`
	RefreshIntervalSeconds int    `json:"refresh_interval_seconds"`
	LogRetentionDays       int    `json:"log_retention_days"`
	GlobalProxyID          string `json:"global_proxy_id"`
}

func DefaultSettings() Settings {
	return Settings{Strategy: "round_robin", GlobalConcurrency: 32, AccountConcurrency: 4,
		RequestTimeoutSeconds: 300, RefreshIntervalSeconds: 60, LogRetentionDays: 14}
}

func (s Settings) Validate() error {
	switch {
	case s.Strategy != "round_robin" && s.Strategy != "least_connections":
		return errors.New("调度策略无效")
	case s.GlobalConcurrency < 1 || s.GlobalConcurrency > 1024:
		return errors.New("全局并发须介于 1 和 1024")
	case s.AccountConcurrency < 1 || s.AccountConcurrency > s.GlobalConcurrency:
		return errors.New("单账号并发须介于 1 和全局并发上限")
	case s.RequestTimeoutSeconds < 5 || s.RequestTimeoutSeconds > 3600:
		return errors.New("请求超时须介于 5 和 3600 秒")
	case s.RefreshIntervalSeconds < 15 || s.RefreshIntervalSeconds > 86400:
		return errors.New("自动刷新周期须介于 15 和 86400 秒")
	case s.LogRetentionDays < 1 || s.LogRetentionDays > 365:
		return errors.New("日志保留期限须介于 1 和 365 天")
	}
	return nil
}

func (s *Store) GetSettings(ctx context.Context) (Settings, error) {
	return readSettings(ctx, s.db)
}

func readSettings(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (Settings, error) {
	settings := DefaultSettings()
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT value FROM gateway_settings WHERE id=1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return settings, err
	}
	return settings, settings.Validate()
}

func (s *Store) SaveSettings(ctx context.Context, value Settings) error {
	if err := value.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireProxy(ctx, tx, value.GlobalProxyID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO gateway_settings(id,value) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET value=excluded.value`, raw)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type ModelRule struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Alias   string `json:"alias"`
}

var ErrAliasConflict = errors.New("模型别名已存在或与上游模型 ID 冲突")

func (s *Store) ListModelRules(ctx context.Context) ([]ModelRule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,enabled,alias FROM model_rules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []ModelRule
	for rows.Next() {
		var rule ModelRule
		if err := rows.Scan(&rule.ID, &rule.Enabled, &rule.Alias); err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

func (s *Store) SaveModelRule(ctx context.Context, rule ModelRule) error {
	rule.Alias = strings.TrimSpace(rule.Alias)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if rule.Alias != "" {
		var claimed int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM model_rules WHERE id<>? AND (alias=? OR id=?) LIMIT 1`, rule.ID, rule.Alias, rule.Alias).Scan(&claimed)
		if err == nil {
			return ErrAliasConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_rules(id,enabled,alias) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,alias=excluded.alias`, rule.ID, rule.Enabled, rule.Alias)
	if err != nil {
		return err
	}
	return tx.Commit()
}
