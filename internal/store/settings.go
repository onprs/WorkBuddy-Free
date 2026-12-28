package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type Settings struct {
	Strategy               string `json:"strategy"`
	StickyMode             string `json:"sticky_mode"`
	GlobalConcurrency      int    `json:"global_concurrency"`
	AccountConcurrency     int    `json:"account_concurrency"`
	RequestTimeoutSeconds  int    `json:"request_timeout_seconds"`
	RefreshIntervalSeconds int    `json:"refresh_interval_seconds"`
	LogRetentionDays       int    `json:"log_retention_days"`
	GlobalProxyID          string `json:"global_proxy_id"`
	AutoCheckinEnabled     bool   `json:"auto_checkin_enabled"`
	CheckinWindowStart     string `json:"checkin_window_start"`
	CheckinWindowEnd       string `json:"checkin_window_end"`
	CheckinRetryEnd        string `json:"checkin_retry_end"`
	AutoWelfareEnabled           bool   `json:"auto_welfare_enabled"`
	AutoQuotaSyncEnabled         bool   `json:"auto_quota_sync_enabled"`
	ProtocolCompatMode           bool   `json:"protocol_compat_mode"`
	ProtocolReasoningPassthrough bool   `json:"protocol_reasoning_passthrough"`
	DowngradeForcedToolChoice    bool   `json:"downgrade_forced_tool_choice"`
}

func DefaultSettings() Settings {
	return Settings{
		Strategy: "round_robin", StickyMode: "failover", GlobalConcurrency: 32, AccountConcurrency: 4,
		RequestTimeoutSeconds: 300, RefreshIntervalSeconds: 60, LogRetentionDays: 14,
		AutoCheckinEnabled: true, CheckinWindowStart: "08:00", CheckinWindowEnd: "09:30", CheckinRetryEnd: "10:00",
		AutoWelfareEnabled: false, AutoQuotaSyncEnabled: true,
	}
}

func ParseClockMinute(value string) (int, error) {
	var hour, minute int
	value = strings.TrimSpace(value)
	if len(value) != 5 || value[2] != ':' {
		return 0, errors.New("时间格式须为 HH:MM")
	}
	if _, err := fmt.Sscanf(value, "%02d:%02d", &hour, &minute); err != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, errors.New("时间格式须为有效的 HH:MM")
	}
	return hour*60 + minute, nil
}

func (s Settings) Validate() error {
	startMin, err1 := ParseClockMinute(s.CheckinWindowStart)
	endMin, err2 := ParseClockMinute(s.CheckinWindowEnd)
	retryMin, err3 := ParseClockMinute(s.CheckinRetryEnd)
	switch {
	case s.Strategy != "round_robin" && s.Strategy != "least_connections" && s.Strategy != "expiry_first" && s.Strategy != "quota_weighted":
		return errors.New("调度策略无效")
	case s.StickyMode != "" && s.StickyMode != "failover" && s.StickyMode != "strict":
		return errors.New("粘性会话模式无效")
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
	case err1 != nil || err2 != nil || err3 != nil:
		return errors.New("签到时间窗口格式无效（须为 HH:MM）")
	case startMin >= endMin || endMin > retryMin:
		return errors.New("签到主窗口与重试截止时间须满足 开始 < 主窗结束 ≤ 重试截止")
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
	if settings.StickyMode == "" {
		settings.StickyMode = "failover"
	}
	return settings, settings.Validate()
}

func (s *Store) SaveSettings(ctx context.Context, value Settings) error {
	if value.StickyMode == "" {
		value.StickyMode = "failover"
	}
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
