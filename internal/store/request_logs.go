package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RequestLog 只保存请求元数据和计数，不保存请求或响应正文。
type RequestLog struct {
	RequestID    string    `json:"request_id"`
	AccountID    string    `json:"account_id"`
	KeyID        string    `json:"key_id"`
	Protocol     string    `json:"protocol"`
	Model        string    `json:"model"`
	Result       string    `json:"result"`
	StartedAt    time.Time `json:"started_at"`
	Status       int       `json:"status"`
	DurationMS   int64     `json:"duration_ms"`
	TTFTMS       *int64    `json:"ttft_ms"`
	InputTokens  *int64    `json:"input_tokens"`
	OutputTokens *int64    `json:"output_tokens"`
	TotalTokens  *int64    `json:"total_tokens"`
	CachedTokens *int64    `json:"cached_tokens"`
}

type LogFilter struct {
	From, To      time.Time
	AccountID     string
	Model         string
	KeyID         string
	Status        int
	Limit, Offset int
}

type UsageSummary struct {
	Requests      int64    `json:"requests"`
	InputTokens   *int64   `json:"input_tokens,omitempty"`
	OutputTokens  *int64   `json:"output_tokens,omitempty"`
	TotalTokens   *int64   `json:"total_tokens,omitempty"`
	SuccessRate   *float64 `json:"success_rate,omitempty"`
	AverageTTFTMS *float64 `json:"average_ttft_ms,omitempty"`
}

type UsageTrend struct {
	Hour     time.Time `json:"hour"`
	Requests int64     `json:"requests"`
}
type ModelUsage struct {
	Model       string `json:"model"`
	Requests    int64  `json:"requests"`
	TotalTokens *int64 `json:"total_tokens,omitempty"`
}
type UsageBreakdown struct {
	Trend  []UsageTrend `json:"trend"`
	Models []ModelUsage `json:"models"`
}
type AccountUsage struct {
	Requests     int64      `json:"requests"`
	InputTokens  *int64     `json:"input_tokens,omitempty"`
	OutputTokens *int64     `json:"output_tokens,omitempty"`
	TotalTokens  *int64     `json:"total_tokens,omitempty"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
}

// migrateRequestLogs 在调用方的 SQLite 迁移事务中创建请求日志及累计用量表。
func migrateRequestLogs(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS request_logs (
 request_id TEXT PRIMARY KEY, account_id TEXT NOT NULL DEFAULT '', key_id TEXT NOT NULL DEFAULT '',
 protocol TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '',
 started_at INTEGER NOT NULL, status INTEGER NOT NULL, duration_ms INTEGER NOT NULL,
 ttft_ms INTEGER, input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER, cached_tokens INTEGER
);
CREATE INDEX IF NOT EXISTS request_logs_started ON request_logs(started_at DESC);
CREATE INDEX IF NOT EXISTS request_logs_account ON request_logs(account_id, started_at DESC);
CREATE INDEX IF NOT EXISTS request_logs_model ON request_logs(model, started_at DESC);
CREATE INDEX IF NOT EXISTS request_logs_key ON request_logs(key_id, started_at DESC);
CREATE INDEX IF NOT EXISTS request_logs_status ON request_logs(status, started_at DESC);
CREATE INDEX IF NOT EXISTS request_logs_started_status ON request_logs(started_at DESC, status);
CREATE INDEX IF NOT EXISTS request_logs_failed_started ON request_logs(started_at DESC) WHERE status >= 400 OR result <> 'success';
CREATE TABLE IF NOT EXISTS account_usage (
 account_id TEXT PRIMARY KEY, requests INTEGER NOT NULL DEFAULT 0,
 input_tokens INTEGER, output_tokens INTEGER,
 total_tokens INTEGER, last_used_at INTEGER
);
CREATE TABLE IF NOT EXISTS request_log_ids(request_id TEXT PRIMARY KEY);
INSERT OR IGNORE INTO request_log_ids(request_id) SELECT request_id FROM request_logs;`)
	if err != nil {
		return err
	}
	// SQLite cannot alter NOT NULL columns in place. Rebuild the aggregate table
	// transactionally so existing usage survives upgrades from early v2 schemas.
	rows, err := tx.Query(`PRAGMA table_info(account_usage)`)
	if err != nil {
		return err
	}
	needsRebuild := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		if (name == "input_tokens" || name == "output_tokens" || name == "total_tokens") && notnull != 0 {
			needsRebuild = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if needsRebuild {
		_, err = tx.Exec(`CREATE TABLE account_usage_nullable (
 account_id TEXT PRIMARY KEY, requests INTEGER NOT NULL DEFAULT 0,
 input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER, last_used_at INTEGER
);
INSERT INTO account_usage_nullable(account_id,requests,input_tokens,output_tokens,total_tokens,last_used_at)
 SELECT account_id,requests,input_tokens,output_tokens,total_tokens,last_used_at FROM account_usage;
DROP TABLE account_usage;
ALTER TABLE account_usage_nullable RENAME TO account_usage;`)
	}
	return err
}

// MigrateRequestLogs 独立创建请求日志表，供单独初始化或测试使用。
func (s *Store) MigrateRequestLogs(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrateRequestLogs(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) InsertRequestLogs(ctx context.Context, logs []RequestLog) error {
	if len(logs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO request_log_ids(request_id) VALUES(?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, l := range logs {
		if l.RequestID == "" {
			return errors.New("request log request_id is required")
		}
		res, err := stmt.ExecContext(ctx, l.RequestID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_logs(request_id,account_id,key_id,protocol,model,result,started_at,status,duration_ms,ttft_ms,input_tokens,output_tokens,total_tokens,cached_tokens) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, l.RequestID, l.AccountID, l.KeyID, l.Protocol, l.Model, l.Result, l.StartedAt.UTC().UnixNano(), l.Status, l.DurationMS, l.TTFTMS, l.InputTokens, l.OutputTokens, l.TotalTokens, l.CachedTokens); err != nil {
			return err
		}
		if l.AccountID != "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO account_usage(account_id,requests,input_tokens,output_tokens,total_tokens,last_used_at) VALUES(?,1,?,?,?,?) ON CONFLICT(account_id) DO UPDATE SET requests=requests+1,input_tokens=CASE WHEN input_tokens IS NULL AND excluded.input_tokens IS NULL THEN NULL ELSE COALESCE(input_tokens,0)+COALESCE(excluded.input_tokens,0) END,output_tokens=CASE WHEN output_tokens IS NULL AND excluded.output_tokens IS NULL THEN NULL ELSE COALESCE(output_tokens,0)+COALESCE(excluded.output_tokens,0) END,total_tokens=CASE WHEN total_tokens IS NULL AND excluded.total_tokens IS NULL THEN NULL ELSE COALESCE(total_tokens,0)+COALESCE(excluded.total_tokens,0) END,last_used_at=MAX(last_used_at,excluded.last_used_at)`, l.AccountID, l.InputTokens, l.OutputTokens, l.TotalTokens, l.StartedAt.UTC().UnixNano())
			if err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) QueryRequestLogs(ctx context.Context, f LogFilter) (items []RequestLog, total int, err error) {
	where, args := logWhere(f)
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM request_logs"+where, args...).Scan(&total); err != nil {
		return
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	qa := append(append([]any{}, args...), limit, offset)
	rows, e := s.db.QueryContext(ctx, "SELECT request_id,account_id,key_id,protocol,model,result,started_at,status,duration_ms,ttft_ms,input_tokens,output_tokens,total_tokens,cached_tokens FROM request_logs"+where+" ORDER BY started_at DESC,request_id LIMIT ? OFFSET ?", qa...)
	if e != nil {
		err = e
		return
	}
	defer rows.Close()
	items = make([]RequestLog, 0)
	for rows.Next() {
		var l RequestLog
		var ns int64
		if e = rows.Scan(&l.RequestID, &l.AccountID, &l.KeyID, &l.Protocol, &l.Model, &l.Result, &ns, &l.Status, &l.DurationMS, &l.TTFTMS, &l.InputTokens, &l.OutputTokens, &l.TotalTokens, &l.CachedTokens); e != nil {
			err = e
			return
		}
		l.StartedAt = time.Unix(0, ns).UTC()
		items = append(items, l)
	}
	err = rows.Err()
	return
}

// QueryRecentFailedRequestLogs 直接在 SQL 层过滤并倒序读取最近失败日志，避免全表分页扫描。
func (s *Store) QueryRecentFailedRequestLogs(ctx context.Context, from time.Time, limit int) ([]RequestLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 5
	}
	query := `SELECT request_id,account_id,key_id,protocol,model,result,started_at,status,duration_ms,ttft_ms,input_tokens,output_tokens,total_tokens,cached_tokens FROM request_logs WHERE `
	args := make([]any, 0, 2)
	if !from.IsZero() {
		query += `started_at >= ? AND `
		args = append(args, from.UTC().UnixNano())
	}
	query += `(status >= 400 OR result <> 'success') ORDER BY started_at DESC, request_id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]RequestLog, 0, limit)
	for rows.Next() {
		var l RequestLog
		var ns int64
		if err := rows.Scan(&l.RequestID, &l.AccountID, &l.KeyID, &l.Protocol, &l.Model, &l.Result, &ns, &l.Status, &l.DurationMS, &l.TTFTMS, &l.InputTokens, &l.OutputTokens, &l.TotalTokens, &l.CachedTokens); err != nil {
			return nil, err
		}
		l.StartedAt = time.Unix(0, ns).UTC()
		items = append(items, l)
	}
	return items, rows.Err()
}

func logWhere(f LogFilter) (string, []any) {
	w := []string{"1=1"}
	a := []any{}
	if !f.From.IsZero() {
		w = append(w, "started_at>=?")
		a = append(a, f.From.UTC().UnixNano())
	}
	if !f.To.IsZero() {
		w = append(w, "started_at<=?")
		a = append(a, f.To.UTC().UnixNano())
	}
	if f.AccountID != "" {
		w = append(w, "account_id=?")
		a = append(a, f.AccountID)
	}
	if f.Model != "" {
		w = append(w, "model=?")
		a = append(a, f.Model)
	}
	if f.KeyID != "" {
		w = append(w, "key_id=?")
		a = append(a, f.KeyID)
	}
	if f.Status > 0 {
		w = append(w, "status=?")
		a = append(a, f.Status)
	}
	q := " WHERE "
	for i, v := range w {
		if i > 0 {
			q += " AND "
		}
		q += v
	}
	return q, a
}

func (s *Store) UsageSummary(ctx context.Context, f LogFilter) (UsageSummary, error) {
	var u UsageSummary
	w, a := logWhere(f)
	var in, out, total sql.NullInt64
	var ttft, success sql.NullFloat64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*),SUM(input_tokens),SUM(output_tokens),SUM(total_tokens),AVG(ttft_ms),AVG(CASE WHEN status>=200 AND status<400 AND (result='' OR result='success') THEN 1.0 ELSE 0.0 END) FROM request_logs"+w, a...).Scan(&u.Requests, &in, &out, &total, &ttft, &success)
	if err != nil {
		return u, err
	}
	if in.Valid {
		u.InputTokens = &in.Int64
	}
	if out.Valid {
		u.OutputTokens = &out.Int64
	}
	if total.Valid {
		u.TotalTokens = &total.Int64
	}
	if ttft.Valid {
		v := ttft.Float64
		u.AverageTTFTMS = &v
	}
	if success.Valid {
		v := success.Float64
		u.SuccessRate = &v
	}
	return u, nil
}

func (s *Store) UsageBreakdown(ctx context.Context, f LogFilter) (UsageBreakdown, error) {
	var b UsageBreakdown
	w, a := logWhere(f)
	rows, err := s.db.QueryContext(ctx, "SELECT (started_at/3600000000000)*3600000000000,COUNT(*) FROM request_logs"+w+" GROUP BY 1 ORDER BY 1", a...)
	if err != nil {
		return b, err
	}
	b.Trend = []UsageTrend{}
	for rows.Next() {
		var ns, n int64
		if err = rows.Scan(&ns, &n); err != nil {
			rows.Close()
			return b, err
		}
		b.Trend = append(b.Trend, UsageTrend{Hour: time.Unix(0, ns).UTC(), Requests: n})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return b, err
	}
	rows, err = s.db.QueryContext(ctx, "SELECT model,COUNT(*),SUM(total_tokens) FROM request_logs"+w+" GROUP BY model ORDER BY COUNT(*) DESC,model", a...)
	if err != nil {
		return b, err
	}
	b.Models = []ModelUsage{}
	defer rows.Close()
	for rows.Next() {
		var m ModelUsage
		var total sql.NullInt64
		if err = rows.Scan(&m.Model, &m.Requests, &total); err != nil {
			return b, err
		}
		if total.Valid {
			m.TotalTokens = &total.Int64
		}
		b.Models = append(b.Models, m)
	}
	return b, rows.Err()
}

func (s *Store) AccountUsage(ctx context.Context) (map[string]AccountUsage, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT account_id,requests,input_tokens,output_tokens,total_tokens,last_used_at FROM account_usage ORDER BY account_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]AccountUsage)
	for rows.Next() {
		var id string
		var u AccountUsage
		var in, output, total, ns sql.NullInt64
		if err = rows.Scan(&id, &u.Requests, &in, &output, &total, &ns); err != nil {
			return nil, err
		}
		if in.Valid {
			u.InputTokens = &in.Int64
		}
		if output.Valid {
			u.OutputTokens = &output.Int64
		}
		if total.Valid {
			u.TotalTokens = &total.Int64
		}
		if ns.Valid {
			t := time.Unix(0, ns.Int64).UTC()
			u.LastUsedAt = &t
		}
		out[id] = u
	}
	return out, rows.Err()
}

func (s *Store) PruneRequestLogs(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM request_logs WHERE started_at<?", before.UTC().UnixNano())
	return err
}
