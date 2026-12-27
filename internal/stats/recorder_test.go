package stats

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/store"
)

func TestFailedBatchLogsMetadataOnly(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "failed.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.MigrateRequestLogs(context.Background()); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	r := New(db, slog.New(slog.NewTextHandler(&logged, nil)), func() int { return 0 })
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	secret := "private request body"
	r.Record(store.RequestLog{RequestID: "failed", Model: secret, StartedAt: time.Now(), Status: 200})
	r.Close()
	if r.Dropped() != 1 {
		t.Fatalf("dropped=%d", r.Dropped())
	}
	if strings.Contains(logged.String(), secret) {
		t.Fatalf("recorder logged request content: %q", logged.String())
	}
}

func TestCloseFlushesQueuedRequestLogs(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "stats.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.MigrateRequestLogs(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)), func() int { return 0 })
	for i := 0; i < 12; i++ {
		r.Record(store.RequestLog{RequestID: string(rune('a' + i)), AccountID: "acct", StartedAt: time.Now(), Status: 200})
	}
	r.Close()
	items, total, err := db.QueryRequestLogs(context.Background(), store.LogFilter{Limit: 20})
	if err != nil || total != 12 || len(items) != 12 {
		t.Fatalf("close did not flush: items=%d total=%d err=%v", len(items), total, err)
	}
	if r.Dropped() != 0 {
		t.Fatalf("dropped=%d", r.Dropped())
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
}
