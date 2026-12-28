package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestRequestLogsFilterUsageAndRetention(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "logs.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = migrateRequestLogs(tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	one, two := int64(10), int64(20)
	logs := []RequestLog{{RequestID: "a", AccountID: "acct", KeyID: "key-a", Model: "m1", StartedAt: now, Status: 200, InputTokens: &one, TotalTokens: &one}, {RequestID: "b", AccountID: "acct", KeyID: "key-b", Model: "m2", StartedAt: now.Add(time.Minute), Status: 500, OutputTokens: &two}}
	if err = s.InsertRequestLogs(ctx, logs); err != nil {
		t.Fatal(err)
	}
	items, total, err := s.QueryRequestLogs(ctx, LogFilter{From: now, To: now.Add(30 * time.Second), AccountID: "acct", KeyID: "key-a", Status: 200, Limit: 10})
	if err != nil || total != 1 || len(items) != 1 || items[0].RequestID != "a" {
		t.Fatalf("filtered logs = %#v total=%d err=%v", items, total, err)
	}
	summary, err := s.UsageSummary(ctx, LogFilter{AccountID: "acct"})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Requests != 2 || summary.InputTokens == nil || *summary.InputTokens != 10 || summary.OutputTokens == nil || *summary.OutputTokens != 20 {
		t.Fatalf("summary = %#v", summary)
	}
	if summary.SuccessRate == nil || *summary.SuccessRate != 0.5 {
		t.Fatalf("success rate = %#v", summary.SuccessRate)
	}
	accounts, err := s.AccountUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if accounts["acct"].Requests != 2 || accounts["acct"].TotalTokens == nil || *accounts["acct"].TotalTokens != 10 {
		t.Fatalf("account usage = %#v", accounts)
	}
	if err = s.PruneRequestLogs(ctx, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	items, total, err = s.QueryRequestLogs(ctx, LogFilter{})
	if err != nil || total != 1 || len(items) != 1 || items[0].RequestID != "b" {
		t.Fatalf("after prune = %#v total=%d err=%v", items, total, err)
	}
	accounts, err = s.AccountUsage(ctx)
	if err != nil || accounts["acct"].Requests != 2 || accounts["acct"].TotalTokens == nil || *accounts["acct"].TotalTokens != 10 {
		t.Fatalf("retained aggregate = %#v err=%v", accounts, err)
	}
	// Replaying a pruned request ID must not count its usage twice.
	if err = s.InsertRequestLogs(ctx, []RequestLog{{RequestID: "a", AccountID: "acct", StartedAt: now, Status: 200, TotalTokens: &one}}); err != nil {
		t.Fatal(err)
	}
	accounts, err = s.AccountUsage(ctx)
	if err != nil || accounts["acct"].Requests != 2 || accounts["acct"].TotalTokens == nil || *accounts["acct"].TotalTokens != 10 {
		t.Fatalf("replayed usage = %#v err=%v", accounts, err)
	}
}

func TestRequestLogsMigrationMakesTokenTotalsNullable(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "legacy.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`DROP TABLE account_usage;
CREATE TABLE account_usage(account_id TEXT PRIMARY KEY,requests INTEGER NOT NULL DEFAULT 0,input_tokens INTEGER NOT NULL DEFAULT 0,output_tokens INTEGER NOT NULL DEFAULT 0,total_tokens INTEGER NOT NULL DEFAULT 0,last_used_at INTEGER);
INSERT INTO account_usage VALUES('legacy',7,11,13,24,123);`); err != nil {
		t.Fatal(err)
	}
	if err := s.MigrateRequestLogs(context.Background()); err != nil {
		t.Fatal(err)
	}
	usage, err := s.AccountUsage(context.Background())
	if err != nil || usage["legacy"].Requests != 7 || usage["legacy"].TotalTokens == nil || *usage["legacy"].TotalTokens != 24 {
		t.Fatalf("migrated usage = %#v err=%v", usage, err)
	}
	if err := s.InsertRequestLogs(context.Background(), []RequestLog{{RequestID: "legacy-new", AccountID: "legacy", StartedAt: time.Now(), Status: 200}}); err != nil {
		t.Fatal(err)
	}
	usage, err = s.AccountUsage(context.Background())
	if err != nil || usage["legacy"].Requests != 8 || usage["legacy"].InputTokens == nil || *usage["legacy"].InputTokens != 11 {
		t.Fatalf("post-migration usage = %#v err=%v", usage, err)
	}
}

func TestRequestLogsUnknownUsageAndStreamFailures(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "unknown.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.MigrateRequestLogs(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRequestLogs(ctx, []RequestLog{
		{RequestID: "unknown", AccountID: "acct", StartedAt: time.Now(), Status: 200},
		{RequestID: "stream", AccountID: "acct", StartedAt: time.Now(), Status: 200, Result: "stream_error"},
		{RequestID: "stream-eof", AccountID: "acct", StartedAt: time.Now(), Status: 200, Result: "upstream_stream_eof"},
		{RequestID: "unowned", StartedAt: time.Now(), Status: 200},
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := s.AccountUsage(ctx)
	if err != nil || usage["acct"].InputTokens != nil || usage["acct"].OutputTokens != nil || usage["acct"].TotalTokens != nil || usage["acct"].Requests != 3 {
		t.Fatalf("unknown account usage = %#v err=%v", usage, err)
	}
	summary, err := s.UsageSummary(ctx, LogFilter{})
	if err != nil || summary.SuccessRate == nil || *summary.SuccessRate != 2.0/4.0 {
		t.Fatalf("summary = %#v err=%v", summary, err)
	}
}

func TestQueryRecentFailedRequestLogsSQLFilterAndIndex(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "failed_logs.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	dayStart := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	logs := make([]RequestLog, 0, 260)
	// 昨日失败日志不应进入今日查询
	logs = append(logs, RequestLog{
		RequestID: "yesterday-fail", AccountID: "a1", Model: "m", Result: "upstream_error",
		StartedAt: dayStart.Add(-time.Minute), Status: 502,
	})
	for i := range 250 {
		logs = append(logs, RequestLog{
			RequestID: "ok-" + time.Duration(i).String(), AccountID: "a1", Model: "m", Result: "success",
			StartedAt: dayStart.Add(time.Duration(i) * time.Second), Status: 200,
		})
	}
	for i := range 7 {
		status := 502
		result := "upstream_error"
		if i == 6 {
			status = 200
			result = "stream_error"
		}
		logs = append(logs, RequestLog{
			RequestID: "fail-" + string(rune('0'+i)), AccountID: "a1", Model: "m", Result: result,
			StartedAt: dayStart.Add(time.Duration(300+i) * time.Second), Status: status,
		})
	}
	if err := s.InsertRequestLogs(ctx, logs); err != nil {
		t.Fatal(err)
	}

	got, err := s.QueryRecentFailedRequestLogs(ctx, dayStart, 5)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{"fail-6", "fail-5", "fail-4", "fail-3", "fail-2"}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d failed logs, want %d: %#v", len(got), len(wantIDs), got)
	}
	for i, want := range wantIDs {
		if got[i].RequestID != want {
			t.Fatalf("failed[%d] = %q, want %q", i, got[i].RequestID, want)
		}
	}

	// 验证 SQLite 查询计划命中失败日志部分索引
	rows, err := s.db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT request_id FROM request_logs WHERE started_at >= ? AND (status >= 400 OR result <> 'success') ORDER BY started_at DESC, request_id LIMIT 5`, dayStart.UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	usedIndex := false
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		if detail != "" && (containsSubstring(detail, "request_logs_failed_started") || containsSubstring(detail, "request_logs_started")) {
			usedIndex = true
		}
	}
	if !usedIndex {
		t.Fatal("expected SQLite query plan to use request_logs index")
	}
}

func containsSubstring(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
