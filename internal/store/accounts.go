package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

type AccountState struct {
	AccountID      string   `json:"account_id"`
	Status         string   `json:"status"`
	LastError      string   `json:"last_error,omitempty"`
	ReadyAt        int64    `json:"ready_at,omitempty"`
	LastRefreshAt  int64    `json:"last_refresh_at,omitempty"`
	Plan           string   `json:"plan,omitempty"`
	QuotaRemaining *float64 `json:"quota_remaining,omitempty"`
	QuotaTotal     *float64 `json:"quota_total,omitempty"`
	QuotaUnit      string   `json:"quota_unit,omitempty"`
	QuotaResetAt   int64    `json:"quota_reset_at,omitempty"`
	QuotaUpdatedAt int64    `json:"quota_updated_at,omitempty"`
}

func (s *Store) AccountCount(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM accounts").Scan(&count)
	return count, err
}

func (s *Store) queryAccountStates(ctx context.Context) (map[string]AccountState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account_id,status,last_error,ready_at,last_refresh_at,plan,quota_remaining,quota_total,quota_unit,quota_reset_at,quota_updated_at FROM account_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]AccountState)
	for rows.Next() {
		var item AccountState
		if err := rows.Scan(&item.AccountID, &item.Status, &item.LastError, &item.ReadyAt, &item.LastRefreshAt, &item.Plan, &item.QuotaRemaining, &item.QuotaTotal, &item.QuotaUnit, &item.QuotaResetAt, &item.QuotaUpdatedAt); err != nil {
			return nil, err
		}
		result[item.AccountID] = item
	}
	return result, rows.Err()
}

func (s *Store) AccountStates(ctx context.Context) (map[string]AccountState, error) {
	snap, err := s.loadAccountSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]AccountState, len(snap.states))
	for id, st := range snap.states {
		result[id] = cloneAccountState(st)
	}
	return result, nil
}

func (s *Store) AccountSnapshot(ctx context.Context) ([]credential.Credential, map[string]AccountState, error) {
	snap, err := s.loadAccountSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	accounts := make([]credential.Credential, len(snap.accounts))
	for i, acc := range snap.accounts {
		accounts[i] = cloneCredential(acc)
	}
	states := make(map[string]AccountState, len(snap.states))
	for id, st := range snap.states {
		states[id] = cloneAccountState(st)
	}
	return accounts, states, nil
}

// MarkAccountHealth 仅更新请求所用凭据，避免旧请求污染重新导入的账号。
func (s *Store) MarkAccountHealth(ctx context.Context, expected credential.Credential, status, reason string, ready time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sealed []byte
	if err := tx.QueryRowContext(ctx, `SELECT sealed_credential FROM accounts WHERE id=?`, expected.ID).Scan(&sealed); err != nil {
		return err
	}
	plain, err := credential.Open(s.key, sealed)
	if err != nil {
		return err
	}
	var current credential.Credential
	if err := json.Unmarshal(plain, &current); err != nil {
		return err
	}
	if current.AccessToken != expected.AccessToken {
		return nil
	}
	var readyAt int64
	if !ready.IsZero() {
		readyAt = ready.Unix()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_state SET status=?,last_error=?,ready_at=? WHERE account_id=?`, status, reason, readyAt, expected.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAccounts()
	return nil
}

func (s *Store) SetAccountHealth(ctx context.Context, id, status, reason string, ready time.Time) error {
	switch status {
	case "Active", "Disabled", "Expired", "Invalid", "Exhausted", "RateLimited", "Error":
	default:
		return errors.New("无效账号状态")
	}
	var readyAt int64
	if !ready.IsZero() {
		readyAt = ready.Unix()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE account_state SET status=?,last_error=?,ready_at=? WHERE account_id=?`, status, reason, readyAt, id)
	if err == nil {
		s.invalidateAccounts()
	}
	return err
}

func (s *Store) RecordRefresh(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE account_state SET status='Active',last_error='',ready_at=0,last_refresh_at=? WHERE account_id=?`, time.Now().Unix(), id)
	if err == nil {
		s.invalidateAccounts()
	}
	return err
}

func (s *Store) SaveQuota(ctx context.Context, value AccountState) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE account_state SET plan=?,quota_remaining=?,quota_total=?,quota_unit=?,quota_reset_at=?,quota_updated_at=? WHERE account_id=?`,
		value.Plan, value.QuotaRemaining, value.QuotaTotal, value.QuotaUnit, value.QuotaResetAt, now, value.AccountID); err != nil {
		return err
	}
	if value.QuotaRemaining != nil && *value.QuotaRemaining > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE account_state SET status='Active',last_error='',ready_at=0 WHERE account_id=? AND status='Exhausted'`,
			value.AccountID); err != nil {
			return err
		}
	} else if value.QuotaRemaining != nil && *value.QuotaRemaining <= 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE account_state SET status='Exhausted',last_error='upstream_quota_exhausted',ready_at=0 WHERE account_id=? AND status<>'Invalid'`,
			value.AccountID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAccounts()
	return nil
}

type AccountPatch struct {
	Note    *string   `json:"note,omitempty"`
	Group   *string   `json:"group,omitempty"`
	Tags    *[]string `json:"tags,omitempty"`
	Enabled *bool     `json:"enabled,omitempty"`
	ProxyID *string   `json:"proxy_id,omitempty"`
}

func (s *Store) PatchAccount(ctx context.Context, id string, patch AccountPatch) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sealed []byte
	var group, tagsJSON string
	var c credential.Credential
	if err := tx.QueryRowContext(ctx, `SELECT sealed_credential,enabled,proxy_id,account_group,tags FROM accounts WHERE id=?`, id).Scan(&sealed, &c.Enabled, &c.ProxyID, &group, &tagsJSON); err != nil {
		return err
	}
	enabled, proxyID := c.Enabled, c.ProxyID
	plain, err := credential.Open(s.key, sealed)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(plain, &c); err != nil {
		return err
	}
	c.Enabled, c.ProxyID, c.Group, c.Tags = enabled, proxyID, group, unmarshalStringList(tagsJSON)
	if patch.Note != nil {
		c.Note = *patch.Note
	}
	if len(c.Note) > 1024 {
		return errors.New("账号备注过长")
	}
	if patch.Group != nil {
		normalizedGroup, err := credential.NormalizeGroup(*patch.Group)
		if err != nil {
			return err
		}
		c.Group = normalizedGroup
	}
	if patch.Tags != nil {
		normalizedTags, err := credential.NormalizeTags(*patch.Tags)
		if err != nil {
			return err
		}
		c.Tags = normalizedTags
	}
	if patch.Enabled != nil {
		c.Enabled = *patch.Enabled
	}
	if patch.ProxyID != nil {
		if err := requireProxy(ctx, tx, *patch.ProxyID); err != nil {
			return err
		}
		c.ProxyID = *patch.ProxyID
	}
	c.UpdatedAt = time.Now().UTC()
	plain, err = c.Marshal()
	if err != nil {
		return err
	}
	sealed, err = credential.Seal(s.key, plain)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET sealed_credential=?,enabled=?,proxy_id=?,account_group=?,tags=?,updated_at=? WHERE id=?`,
		sealed, c.Enabled, c.ProxyID, c.Group, marshalStringList(c.Tags), c.UpdatedAt.Unix(), id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateAccounts()
	return nil
}

func (s *Store) ChangeAPIKeyNote(ctx context.Context, id, note string) error {
	if len(note) > 1024 {
		return errors.New("API Key 备注过长")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE api_keys SET note=? WHERE id=?`, note, id)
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
