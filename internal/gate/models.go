package gate

import (
	"context"
	"crypto/sha256"
	"errors"
	"sort"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

type ModelView struct {
	ID               string   `json:"id"`
	Name             string   `json:"name,omitempty"`
	AccountCount     int      `json:"account_count"`
	Regions          []string `json:"regions"`
	MaxInputTokens   int64    `json:"max_input_tokens,omitempty"`
	MaxOutputTokens  int64    `json:"max_output_tokens,omitempty"`
	SupportsImages   *bool    `json:"supports_images,omitempty"`
	Reasoning        *bool    `json:"reasoning,omitempty"`
	SupportsToolCall *bool    `json:"supports_tool_call,omitempty"`
	Enabled          bool     `json:"enabled"`
	Alias            string   `json:"alias,omitempty"`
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

const (
	modelNegTTL      = 12 * time.Hour
	maxModelNegCache = 8192
)

type modelNegKey struct {
	accountID string
	modelID   string
}

type modelNegEntry struct {
	code    int
	expires time.Time
}

func (g *Gateway) markModelUnavailable(accountID, modelID string, code int) {
	if accountID == "" || modelID == "" {
		return
	}
	now := g.now()
	g.negMu.Lock()
	defer g.negMu.Unlock()
	if g.modelNegCache == nil {
		g.modelNegCache = make(map[modelNegKey]modelNegEntry)
	}
	if len(g.modelNegCache) >= maxModelNegCache {
		for k, v := range g.modelNegCache {
			if !now.Before(v.expires) {
				delete(g.modelNegCache, k)
			}
		}
		if len(g.modelNegCache) >= maxModelNegCache {
			clear(g.modelNegCache)
		}
	}
	g.modelNegCache[modelNegKey{accountID: accountID, modelID: modelID}] = modelNegEntry{
		code:    code,
		expires: now.Add(modelNegTTL),
	}
}

func (g *Gateway) modelNegCode(accountID, modelID string, now time.Time) (int, bool) {
	g.negMu.RLock()
	entry, ok := g.modelNegCache[modelNegKey{accountID: accountID, modelID: modelID}]
	g.negMu.RUnlock()
	if !ok || !now.Before(entry.expires) {
		return 0, false
	}
	return entry.code, true
}

func (g *Gateway) isModelBlocked(accountID, modelID string, now time.Time) bool {
	_, blocked := g.modelNegCode(accountID, modelID, now)
	return blocked
}

func (g *Gateway) clearAccountModelBlocks(accountID string) {
	if accountID == "" {
		return
	}
	g.negMu.Lock()
	for k := range g.modelNegCache {
		if k.accountID == accountID {
			delete(g.modelNegCache, k)
		}
	}
	g.negMu.Unlock()
}

func (g *Gateway) cachedModels(account credential.Credential) (catalogCache, bool) {
	g.catalogMu.Lock()
	defer g.catalogMu.Unlock()
	cached, ok := g.catalog[account.ID]
	return cached, ok && cached.token == sha256.Sum256([]byte(account.AccessToken)) && g.now().Before(cached.staleUntil)
}

func (g *Gateway) InvalidateCatalog(id string) {
	g.catalogMu.Lock()
	delete(g.catalog, id)
	g.catalogMu.Unlock()
	g.clearAccountModelBlocks(id)
}

func (g *Gateway) accountModels(ctx context.Context, account credential.Credential, force bool) ([]provider.Model, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cached, exists := g.cachedModels(account)
	if exists && !force && g.now().Before(cached.expires) {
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
	now := g.now()
	g.catalogMu.Lock()
	g.catalog[account.ID] = catalogCache{models: models, token: sha256.Sum256([]byte(current.AccessToken)), expires: now.Add(5 * time.Minute), staleUntil: now.Add(time.Hour)}
	g.catalogMu.Unlock()
	if force {
		g.clearAccountModelBlocks(account.ID)
	}
	flight.models = models
	return models, false, nil
}

func findModel(models []provider.Model, id string) (provider.Model, bool) {
	for _, model := range models {
		if model.ID == id {
			return model, true
		}
	}
	return provider.Model{}, false
}

func hasModel(models []provider.Model, id string) bool {
	_, ok := findModel(models, id)
	return ok
}

func mergeBoolCapability(dst **bool, src *bool) {
	if src == nil {
		return
	}
	if *dst == nil {
		v := *src
		*dst = &v
		return
	}
	if *src {
		v := true
		*dst = &v
	}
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
	views, stale, failures, _, err := g.catalogSummary(ctx, force, store.APIKeyScope{})
	return views, stale, failures, err
}

func (g *Gateway) catalogSummary(ctx context.Context, force bool, scope store.APIKeyScope) ([]ModelView, bool, []CatalogFailure, int, error) {
	allAccounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return nil, false, nil, 0, errStore
	}
	accounts := allAccounts
	if !scope.IsUnrestricted() {
		accounts = make([]credential.Credential, 0, len(allAccounts))
		for _, account := range allAccounts {
			if scope.Allows(account) {
				accounts = append(accounts, account)
			}
		}
	}
	if len(accounts) == 0 {
		return []ModelView{}, false, []CatalogFailure{}, 0, nil
	}
	type result struct {
		account credential.Credential
		models  []provider.Model
		stale   bool
		err     error
	}
	now := g.now()
	results := make(chan result, len(accounts))
	jobs := make(chan credential.Credential)
	for range min(4, len(accounts)) {
		go func() {
			for account := range jobs {
				status := EffectiveStatus(account, states[account.ID], now)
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
	okAccounts := 0
	for range accounts {
		item := <-results
		if item.err != nil {
			if !item.account.Enabled {
				continue
			}
			failures = append(failures, CatalogFailure{AccountID: item.account.ID, Code: mapProviderError(item.err).Code})
			continue
		}
		okAccounts++
		stale = stale || item.stale
		for _, model := range item.models {
			if g.isModelBlocked(item.account.ID, model.ID, now) {
				continue
			}
			view := merged[model.ID]
			if view == nil {
				view = &ModelView{ID: model.ID, Name: model.Name, Enabled: true, Regions: []string{}, MaxInputTokens: model.MaxInputTokens, MaxOutputTokens: model.MaxOutputTokens}
				merged[model.ID] = view
			} else {
				if view.Name == "" && model.Name != "" {
					view.Name = model.Name
				}
				if model.MaxInputTokens > view.MaxInputTokens {
					view.MaxInputTokens = model.MaxInputTokens
				}
				if model.MaxOutputTokens > view.MaxOutputTokens {
					view.MaxOutputTokens = model.MaxOutputTokens
				}
			}
			mergeBoolCapability(&view.SupportsImages, model.SupportsImages)
			mergeBoolCapability(&view.Reasoning, model.SupportsReasoning)
			mergeBoolCapability(&view.SupportsToolCall, model.SupportsToolCall)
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
	return views, stale, failures, okAccounts, nil
}

func (g *Gateway) Models(ctx context.Context) ([]provider.Model, bool, error) {
	return g.ModelsForKey(ctx, "")
}

func (g *Gateway) ModelsForKey(ctx context.Context, keyID string) ([]provider.Model, bool, error) {
	scope := g.Store.APIKeyScope(keyID)
	views, stale, failures, okAccounts, err := g.catalogSummary(ctx, false, scope)
	if err != nil {
		return nil, false, err
	}
	if len(views) == 0 {
		if okAccounts > 0 {
			return []provider.Model{}, stale, nil
		}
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
		models = append(models, provider.Model{
			ID:                view.ID,
			Name:              view.Name,
			MaxInputTokens:    view.MaxInputTokens,
			MaxOutputTokens:   view.MaxOutputTokens,
			SupportsImages:    view.SupportsImages,
			SupportsReasoning: view.Reasoning,
			SupportsToolCall:  view.SupportsToolCall,
		})
		if view.Alias != "" && view.Alias != view.ID {
			models = append(models, provider.Model{
				ID:                view.Alias,
				Name:              view.Name,
				MaxInputTokens:    view.MaxInputTokens,
				MaxOutputTokens:   view.MaxOutputTokens,
				SupportsImages:    view.SupportsImages,
				SupportsReasoning: view.Reasoning,
				SupportsToolCall:  view.SupportsToolCall,
			})
		}
	}
	return models, stale, nil
}
