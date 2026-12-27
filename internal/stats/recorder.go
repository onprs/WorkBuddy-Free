package stats

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onprs/workbuddy-free/internal/store"
)

const (
	queueCapacity = 256
	flushInterval = 250 * time.Millisecond
	writeTimeout  = 2 * time.Second
)

// Recorder asynchronously batches metadata-only request logs into SQLite.
type Recorder struct {
	store         *store.Store
	logger        *slog.Logger
	retentionDays func() int
	queue         chan store.RequestLog
	done          chan struct{}
	mu            sync.Mutex
	closed        bool
	dropped       atomic.Uint64
}

func New(db *store.Store, logger *slog.Logger, retentionDays func() int) *Recorder {
	if logger == nil {
		logger = slog.Default()
	}
	if retentionDays == nil {
		retentionDays = func() int { return 0 }
	}
	r := &Recorder{store: db, logger: logger, retentionDays: retentionDays, queue: make(chan store.RequestLog, queueCapacity), done: make(chan struct{})}
	go r.run()
	return r
}

// Record never waits for SQLite; a full or closed recorder drops the event.
func (r *Recorder) Record(log store.RequestLog) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.dropped.Add(1)
		return
	}
	select {
	case r.queue <- log:
	default:
		r.dropped.Add(1)
	}
}

// Dropped returns the count of records discarded because the bounded queue was full or closed.
func (r *Recorder) Dropped() uint64 { return r.dropped.Load() }

// Close stops accepting records and waits until every queued record has been written.
func (r *Recorder) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	r.mu.Unlock()
	<-r.done
}

func (r *Recorder) run() {
	defer close(r.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	cleanupTicker := time.NewTicker(time.Minute)
	defer cleanupTicker.Stop()
	batch := make([]store.RequestLog, 0, 64)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		err := r.store.InsertRequestLogs(ctx, batch)
		cancel()
		if err != nil {
			r.dropped.Add(uint64(len(batch)))
			r.logger.Error("request log batch write failed", "count", len(batch))
		}
		batch = batch[:0]
	}
	for {
		select {
		case entry, ok := <-r.queue:
			if !ok {
				for len(r.queue) > 0 {
					batch = append(batch, <-r.queue)
					if len(batch) == cap(batch) {
						flush()
					}
				}
				flush()
				return
			}
			batch = append(batch, entry)
			if len(batch) == cap(batch) {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-cleanupTicker.C:
			days := r.retentionDays()
			if days > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
				err := r.store.PruneRequestLogs(ctx, time.Now().AddDate(0, 0, -days))
				cancel()
				if err != nil {
					r.logger.Error("request log retention cleanup failed")
				}
			}
		}
	}
}
