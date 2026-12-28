package store

import (
	"context"
	"time"
)

type AccountCheckin struct {
	AccountID      string   `json:"account_id"`
	PlanDay        string   `json:"plan_day,omitempty"`
	Status         string   `json:"status,omitempty"`
	Attempts       int      `json:"attempts"`
	FirstAt        int64    `json:"first_at,omitempty"`
	RetryAt        int64    `json:"retry_at,omitempty"`
	RetryEnd       bool     `json:"retry_end,omitempty"`
	LastAt         int64    `json:"last_at,omitempty"`
	LastSuccessDay string   `json:"last_success_day,omitempty"`
	Credit         *float64 `json:"credit,omitempty"`
	StreakDays     int      `json:"streak_days,omitempty"`
	WelfareDay     string   `json:"welfare_day,omitempty"`
	Message        string   `json:"message,omitempty"`
	UpdatedAt      int64    `json:"updated_at,omitempty"`
}

func cloneAccountCheckin(item AccountCheckin) AccountCheckin {
	item.Credit = cloneFloatPtr(item.Credit)
	return item
}

func (s *Store) loadCheckinSnapshot(ctx context.Context) (*checkinSnapshot, error) {
	if snap := s.checkinCache.Load(); snap != nil {
		return snap, nil
	}
	s.checkinLoadMu.Lock()
	defer s.checkinLoadMu.Unlock()
	if snap := s.checkinCache.Load(); snap != nil {
		return snap, nil
	}
	s.cacheMu.Lock()
	gen := s.checkinGen
	s.cacheMu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT account_id,plan_day,status,attempts,first_at,retry_at,retry_end,last_at,last_success_day,credit,streak_days,welfare_day,message,updated_at FROM account_checkins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]AccountCheckin)
	for rows.Next() {
		var item AccountCheckin
		var retryEnd int
		if err := rows.Scan(&item.AccountID, &item.PlanDay, &item.Status, &item.Attempts, &item.FirstAt, &item.RetryAt, &retryEnd, &item.LastAt, &item.LastSuccessDay, &item.Credit, &item.StreakDays, &item.WelfareDay, &item.Message, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.RetryEnd = retryEnd != 0
		out[item.AccountID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &checkinSnapshot{items: out}
	s.checkinLoads.Add(1)
	s.cacheMu.Lock()
	if s.checkinGen == gen {
		s.checkinCache.Store(snap)
	}
	s.cacheMu.Unlock()
	return snap, nil
}

func (s *Store) AccountCheckins(ctx context.Context) (map[string]AccountCheckin, error) {
	snap, err := s.loadCheckinSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]AccountCheckin, len(snap.items))
	for id, item := range snap.items {
		out[id] = cloneAccountCheckin(item)
	}
	return out, nil
}

func (s *Store) GetAccountCheckin(ctx context.Context, id string) (AccountCheckin, error) {
	snap, err := s.loadCheckinSnapshot(ctx)
	if err != nil {
		return AccountCheckin{}, err
	}
	item, ok := snap.items[id]
	if !ok {
		return AccountCheckin{AccountID: id}, nil
	}
	return cloneAccountCheckin(item), nil
}

func (s *Store) SaveAccountCheckin(ctx context.Context, item AccountCheckin) error {
	item.UpdatedAt = time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO account_checkins(
account_id,plan_day,status,attempts,first_at,retry_at,retry_end,last_at,last_success_day,credit,streak_days,welfare_day,message,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(account_id) DO UPDATE SET
plan_day=excluded.plan_day,status=excluded.status,attempts=excluded.attempts,first_at=excluded.first_at,
retry_at=excluded.retry_at,retry_end=excluded.retry_end,last_at=excluded.last_at,last_success_day=excluded.last_success_day,
credit=excluded.credit,streak_days=excluded.streak_days,welfare_day=excluded.welfare_day,message=excluded.message,updated_at=excluded.updated_at`,
		item.AccountID, item.PlanDay, item.Status, item.Attempts, item.FirstAt, item.RetryAt, boolInt(item.RetryEnd),
		item.LastAt, item.LastSuccessDay, item.Credit, item.StreakDays, item.WelfareDay, item.Message, item.UpdatedAt)
	if err == nil {
		s.invalidateCheckins()
	}
	return err
}

// ClaimCheckinSlot 在持久化中原子预占当日定时尝试槽位，防止并发或重启重复请求上游。
func (s *Store) ClaimCheckinSlot(ctx context.Context, accountID, day string, attempt int, nowMS int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var planDay, status string
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT plan_day,status,attempts FROM account_checkins WHERE account_id=?`, accountID).Scan(&planDay, &status, &attempts)
	if err != nil {
		return false, err
	}
	if planDay != day || status == "running" || status == "checked" || status == "already" || status == "missed" || attempts >= attempt {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE account_checkins SET status='running',attempts=?,last_at=?,message='正在签到',updated_at=? WHERE account_id=? AND plan_day=? AND status<>'running' AND attempts<?`,
		attempt, nowMS, time.Now().Unix(), accountID, day, attempt)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.invalidateCheckins()
	return true, nil
}

// RecoverInterruptedCheckins 在网关启动时清理残留的 running 状态，避免中断请求卡死或重复提交。
func (s *Store) RecoverInterruptedCheckins(ctx context.Context) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `UPDATE account_checkins SET status='failed',retry_end=CASE WHEN attempts>=2 THEN 1 ELSE retry_end END,message='上次尝试未确认结果；等待计划重试或手动执行',updated_at=? WHERE status='running'`, now)
	if err == nil {
		s.invalidateCheckins()
	}
	return err
}
