package gate

import (
	"context"
	"crypto/sha256"
	"errors"
	"sort"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
)

type ModelView struct {
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	AccountCount    int      `json:"account_count"`
	Regions         []string `json:"regions"`
	MaxInputTokens  int64    `json:"max_input_tokens,omitempty"`
	MaxOutputTokens int64    `json:"max_output_tokens,omitempty"`
	Enabled         bool     `json:"enabled"`
	Alias           string   `json:"alias,omitempty"`
}

type CatalogFailure struct {
	AccountID string `json:"account_id"`
	Code      string `json:"code"`
}

type catalogCache struct {
	models     []provider.Model
	token      [32]byte
	expires    time.Time
	staleUntil time.Time
}

type catalogFlight struct {
	done   chan struct{}
	models []provider.Model
	stale  bool
	err    error
}

func (g *Gateway) cachedModels(account credential.Credential) (catalogCache, bool) {
	g.catalogMu.Lock()
	defer g.catalogMu.Unlock()
	cached, ok := g.catalog[account.ID]
	return cached, ok && cached.token == sha256.Sum256([]byte(account.AccessToken)) && time.Now().Before(cached.staleUntil)
}

func (g *Gateway) InvalidateCatalog(id string) {
	g.catalogMu.Lock()
	delete(g.catalog, id)
	g.catalogMu.Unlock()
}

func (g *Gateway) accountModels(ctx context.Context, account credential.Credential, force bool) ([]provider.Model, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cached, exists := g.cachedModels(account)
	if exists && !force && time.Now().Before(cached.expires) {
		return cached.models, false, nil
	}
	g.catalogMu.Lock()
	if current := g.catalogFlights[account.ID]; current != nil {
		g.catalogMu.Unlock()
		select {
		case <-current.done:
			return current.models, current.stale, current.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	flight := &catalogFlight{done: make(chan struct{})}
	g.catalogFlights[account.ID] = flight
	g.catalogMu.Unlock()
	defer func() {
		g.catalogMu.Lock()
		delete(g.catalogFlights, account.ID)
		close(flight.done)
		g.catalogMu.Unlock()
	}()
	control, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.controlTimeout())
	defer cancel()
	select {
	case g.catalogSlots <- struct{}{}:
		defer func() { <-g.catalogSlots }()
	case <-control.Done():
		flight.err = control.Err()
		return nil, false, flight.err
	}
	current, err := g.Store.GetAccount(account.ID)
	if err == nil && !current.Enabled {
		err = errNoAccount
	}
	if err == nil {
		current, err = g.freshAccount(control, current)
	}
	var models []provider.Model
	if err == nil {
		models, err = g.Provider.Models(g.accountContext(control, current), current)
		if unauthorized(err) && current.RefreshToken != "" {
			current, err = g.refresh(control, current)
			if err == nil {
				models, err = g.Provider.Models(g.accountContext(control, current), current)
			}
		}
	}
	if err != nil {
		g.observeFailure(control, current, err)
		var upstream *provider.UpstreamError
		canUseStale := !errors.As(err, &upstream) || upstream.StatusCode >= 500
		if exists && canUseStale && control.Err() == nil {
			flight.models, flight.stale = cached.models, true
			return flight.models, true, nil
		}
		flight.err = err
		return nil, false, err
	}
	g.catalogMu.Lock()
	g.catalog[account.ID] = catalogCache{models: models, token: sha256.Sum256([]byte(current.AccessToken)), expires: time.Now().Add(5 * time.Minute), staleUntil: time.Now().Add(time.Hour)}
	g.catalogMu.Unlock()
	flight.models = models
	return models, false, nil
}

func hasModel(models []provider.Model, id string) bool {
	for _, model := range models {
		if model.ID == id {
			return true
		}
	}
	return false
}

func (g *Gateway) modelMaxOutputTokens(account credential.Credential, modelID string) int64 {
	cached, ok := g.cachedModels(account)
	if !ok {
		return 0
	}
	for _, model := range cached.models {
		if model.ID == modelID && model.MaxOutputTokens > 0 {
			return model.MaxOutputTokens
		}
	}
	return 0
}

// Catalog 按账号独立获取授权目录，仅合并真实返回的模型。
func (g *Gateway) Catalog(ctx context.Context, force bool) ([]ModelView, bool, []CatalogFailure, error) {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return nil, false, nil, errStore
	}
	if len(accounts) == 0 {
		return []ModelView{}, false, []CatalogFailure{}, nil
	}
	type result struct {
		account credential.Credential
		models  []provider.Model
		stale   bool
		err     error
	}
	results := make(chan result, len(accounts))
	jobs := make(chan credential.Credential)
	for range min(4, len(accounts)) {
		go func() {
			for account := range jobs {
				status := EffectiveStatus(account, states[account.ID], time.Now())
				if status == "Invalid" || status == "Disabled" || status == "Exhausted" || status == "RateLimited" || status == "Error" {
					if cached, ok := g.cachedModels(account); ok {
						results <- result{account: account, models: cached.models, stale: true}
					} else {
						results <- result{account: account, err: errNoAccount}
					}
					continue
				}
				models, stale, err := g.accountModels(ctx, account, force)
				results <- result{account: account, models: models, stale: stale, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, account := range accounts {
			jobs <- account
		}
	}()
	merged := make(map[string]*ModelView)
	failures := make([]CatalogFailure, 0)
	stale := false
	for range accounts {
		item := <-results
		if item.err != nil {
			if !item.account.Enabled {
				continue
			}
			failures = append(failures, CatalogFailure{AccountID: item.account.ID, Code: mapProviderError(item.err).Code})
			continue
		}
		stale = stale || item.stale
		for _, model := range item.models {
			view := merged[model.ID]
			if view == nil {
				view = &ModelView{ID: model.ID, Name: model.Name, Enabled: true, Regions: []string{}, MaxInputTokens: model.MaxInputTokens, MaxOutputTokens: model.MaxOutputTokens}
				merged[model.ID] = view
			}
			view.AccountCount++
			found := false
			for _, region := range view.Regions {
				found = found || region == item.account.Region
			}
			if !found {
				view.Regions = append(view.Regions, item.account.Region)
			}
		}
	}
	views := make([]ModelView, 0, len(merged))
	for _, view := range merged {
		for _, rule := range g.Rules() {
			if view.ID == rule.ID {
				view.Enabled, view.Alias = rule.Enabled, rule.Alias
			}
		}
		sort.Strings(view.Regions)
		views = append(views, *view)
	}
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	return views, stale, failures, nil
}

func (g *Gateway) Models(ctx context.Context) ([]provider.Model, bool, error) {
	views, stale, failures, err := g.Catalog(ctx, false)
	if err != nil {
		return nil, false, err
	}
	if len(views) == 0 {
		if len(failures) > 0 {
			return nil, false, &APIError{Status: 503, Type: "server_error", Code: "model_catalog_unavailable", Message: "model catalogs are unavailable"}
		}
		return nil, false, errNoAccount
	}
	models := make([]provider.Model, 0, len(views))
	for _, view := range views {
		if !view.Enabled {
			continue
		}
		models = append(models, provider.Model{ID: view.ID, Name: view.Name, MaxInputTokens: view.MaxInputTokens, MaxOutputTokens: view.MaxOutputTokens})
		if view.Alias != "" && view.Alias != view.ID {
			models = append(models, provider.Model{ID: view.Alias, Name: view.Name, MaxInputTokens: view.MaxInputTokens, MaxOutputTokens: view.MaxOutputTokens})
		}
	}
	return models, stale, nil
}
