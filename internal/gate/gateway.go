package gate

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/scheduler"
	"github.com/onprs/workbuddy-free/internal/store"
	"github.com/onprs/workbuddy-free/internal/transport"
)

type Gateway struct {
	Store    *store.Store
	Provider *provider.Client
	Logger   *slog.Logger
	Record   func(store.RequestLog)

	scheduler      *scheduler.Pool
	settings       atomic.Pointer[store.Settings]
	configMu       sync.Mutex
	modelRules     atomic.Pointer[[]store.ModelRule]
	catalogMu      sync.Mutex
	catalog        map[string]catalogCache
	catalogFlights map[string]*catalogFlight
	catalogSlots   chan struct{}
	flightMu       sync.Mutex
	flights        map[string]*refreshFlight
}

func New(db *store.Store, upstream *provider.Client, logger *slog.Logger) *Gateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{Store: db, Provider: upstream, Logger: logger, scheduler: scheduler.New(),
		catalog: make(map[string]catalogCache), catalogFlights: make(map[string]*catalogFlight), catalogSlots: make(chan struct{}, 4), flights: make(map[string]*refreshFlight)}
}

func (g *Gateway) LoadConfiguration(ctx context.Context) error {
	settings, err := g.Store.GetSettings(ctx)
	if err != nil {
		return err
	}
	rules, err := g.Store.ListModelRules(ctx)
	if err != nil {
		return err
	}
	g.settings.Store(&settings)
	g.modelRules.Store(&rules)
	return nil
}

func (g *Gateway) Settings() store.Settings {
	if settings := g.settings.Load(); settings != nil {
		return *settings
	}
	return store.DefaultSettings()
}

func (g *Gateway) ChangeSettings(ctx context.Context, patch func(*store.Settings)) (store.Settings, error) {
	g.configMu.Lock()
	defer g.configMu.Unlock()
	settings := g.Settings()
	patch(&settings)
	if err := g.Store.SaveSettings(ctx, settings); err != nil {
		return settings, err
	}
	g.settings.Store(&settings)
	return settings, nil
}

func (g *Gateway) Rules() []store.ModelRule {
	if rules := g.modelRules.Load(); rules != nil {
		return *rules
	}
	return nil
}

func (g *Gateway) SetModelRule(ctx context.Context, rule store.ModelRule) error {
	g.configMu.Lock()
	defer g.configMu.Unlock()
	if err := g.Store.SaveModelRule(ctx, rule); err != nil {
		return err
	}
	rules, err := g.Store.ListModelRules(ctx)
	if err == nil {
		g.modelRules.Store(&rules)
	}
	return err
}

func (g *Gateway) Concurrency() (int, map[string]int) { return g.scheduler.Snapshot() }

func (g *Gateway) controlTimeout() time.Duration {
	if g.Provider.ControlTimeout > 0 {
		return g.Provider.ControlTimeout
	}
	return 30 * time.Second
}

func (g *Gateway) accountContext(ctx context.Context, account credential.Credential) context.Context {
	if account.ProxyID != "" {
		return transport.WithProxy(ctx, account.ProxyID)
	}
	return transport.WithProxy(ctx, g.Settings().GlobalProxyID)
}

// RunMaintenance 自动续期和更新目录；上游冷却期间不探测该账号。
func (g *Gateway) RunMaintenance(ctx context.Context) {
	for ctx.Err() == nil {
		wait := time.NewTimer(time.Duration(g.Settings().RefreshIntervalSeconds) * time.Second)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
		_, _, _, _ = g.Catalog(ctx, false)
	}
}
