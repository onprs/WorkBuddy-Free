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
		{RequestID: "unowned", StartedAt: time.Now(), Status: 200},
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := s.AccountUsage(ctx)
	if err != nil || usage["acct"].InputTokens != nil || usage["acct"].OutputTokens != nil || usage["acct"].TotalTokens != nil || usage["acct"].Requests != 2 {
		t.Fatalf("unknown account usage = %#v err=%v", usage, err)
	}
	summary, err := s.UsageSummary(ctx, LogFilter{})
	if err != nil || summary.SuccessRate == nil || *summary.SuccessRate != 2.0/3.0 {
		t.Fatalf("summary = %#v err=%v", summary, err)
	}
}
