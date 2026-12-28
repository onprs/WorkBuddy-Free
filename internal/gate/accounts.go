package gate

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

type refreshFlight struct {
	done    chan struct{}
	account credential.Credential
	err     error
}

func EffectiveStatus(account credential.Credential, state store.AccountState, now time.Time) string {
	if !account.Enabled {
		return "Disabled"
	}
	if state.Status == "Invalid" {
		return "Invalid"
	}
	if state.Status == "Exhausted" && (state.ReadyAt == 0 || state.ReadyAt > now.Unix()) {
		return "Exhausted"
	}
	if state.ReadyAt > now.Unix() {
		return state.Status
	}
	if account.ExpiresAt > 0 && account.ExpiresAt <= now.Unix() {
		return "Expired"
	}
	return "Active"
}

func (g *Gateway) RefreshAccount(ctx context.Context, id string) error {
	account, err := g.Store.GetAccount(id)
	if err != nil {
		return err
	}
	if err := g.checkMaintenance(ctx, account); err != nil {
		return err
	}
	_, err = g.refresh(ctx, account)
	return err
}

func (g *Gateway) CheckAccount(ctx context.Context, id string) error {
	account, err := g.Store.GetAccount(id)
	if err != nil {
		return err
	}
	if err := g.checkMaintenance(ctx, account); err != nil {
		return err
	}
	_, _, err = g.accountModels(ctx, account, true)
	return err
}

func (g *Gateway) RefreshQuota(ctx context.Context, id string) error {
	account, err := g.Store.GetAccount(id)
	if err != nil {
		return err
	}
	if err := g.checkMaintenance(ctx, account); err != nil {
		return err
	}
	return g.refreshQuotaForAccount(ctx, account)
}

func (g *Gateway) refreshQuotaForAccount(ctx context.Context, account credential.Credential) error {
	var err error
	account, err = g.freshAccount(ctx, account)
	if err != nil {
		return err
	}
	quota, err := g.Provider.QuotaWithExpiry(g.accountContext(ctx, account), account)
	if unauthorized(err) && account.RefreshToken != "" {
		if refreshed, rerr := g.refresh(ctx, account); rerr == nil {
			account = refreshed
			quota, err = g.Provider.QuotaWithExpiry(g.accountContext(ctx, account), account)
		}
	}
	if err != nil {
		g.observeFailure(ctx, account, err)
		return err
	}
	return g.Store.SaveQuota(ctx, store.AccountState{AccountID: account.ID, Plan: quota.Plan, QuotaRemaining: quota.Remaining,
		QuotaTotal: quota.Total, QuotaUnit: quota.Unit, QuotaResetAt: quota.ResetAt})
}

func (g *Gateway) checkMaintenance(ctx context.Context, account credential.Credential) error {
	if !account.Enabled {
		return errNoAccount
	}
	states, err := g.Store.AccountStates(ctx)
	if err != nil {
		return err
	}
	state := states[account.ID]
	now := g.now()
	if state.ReadyAt > now.Unix() {
		return coolingError(time.Unix(state.ReadyAt, 0), now)
	}
	return nil
}

func (g *Gateway) freshAccount(ctx context.Context, account credential.Credential) (credential.Credential, error) {
	if account.ExpiresAt <= 0 {
		return account, nil
	}
	margin := int64(0)
	if account.RefreshToken != "" {
		margin = 60
	}
	if g.now().Unix() < account.ExpiresAt-margin {
		return account, nil
	}
	if account.RefreshToken == "" {
		return account, &APIError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "upstream_credential_expired", Message: "upstream credential expired; sign in again"}
	}
	return g.refresh(ctx, account)
}

func (g *Gateway) refresh(ctx context.Context, old credential.Credential) (credential.Credential, error) {
	if err := ctx.Err(); err != nil {
		return old, err
	}
	g.flightMu.Lock()
	if flight := g.flights[old.ID]; flight != nil {
		g.flightMu.Unlock()
		select {
		case <-flight.done:
			return flight.account, flight.err
		case <-ctx.Done():
			return old, ctx.Err()
		}
	}
	flight := &refreshFlight{done: make(chan struct{})}
	g.flights[old.ID] = flight
	g.flightMu.Unlock()

	// 刷新可能轮换凭据。首发者断开不取消共享刷新，等待者仍可以随时退出。
	control, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.controlTimeout())
	defer cancel()
	current, err := g.Store.GetAccount(old.ID)
	if err == nil && !current.Enabled {
		err = errNoAccount
	}
	if err == nil && current.AccessToken == old.AccessToken && current.RefreshToken == old.RefreshToken {
		current, err = g.Provider.Refresh(g.accountContext(control, current), current)
		if err == nil {
			current, err = g.Store.UpdateAccountCredential(old, current)
			if err == nil {
				_ = g.Store.RecordRefresh(control, old.ID)
			}
		}
		if err != nil {
			g.observeFailure(control, old, err)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = errNoAccount
	}
	g.flightMu.Lock()
	flight.account, flight.err = current, err
	delete(g.flights, old.ID)
	close(flight.done)
	g.flightMu.Unlock()
	return current, err
}

func unauthorized(err error) bool {
	var upstream *provider.UpstreamError
	return errors.As(err, &upstream) && upstream.StatusCode == http.StatusUnauthorized
}

func (g *Gateway) observeFailure(ctx context.Context, account credential.Credential, err error) {
	if ctx.Err() != nil {
		return
	}
	var upstream *provider.UpstreamError
	if !errors.As(err, &upstream) {
		return
	}
	var state, code string
	var ready time.Time
	now := g.now()
	switch upstream.StatusCode {
	case http.StatusBadRequest:
		if upstream.Code != 11128 {
			return
		}
		state, code = "Error", "upstream_channel_verification"
		ready = retryDeadline(upstream.RetryAfter, now, time.Minute)
	case http.StatusUnauthorized:
		state, code = "Invalid", "upstream_unauthorized"
	case http.StatusForbidden:
		if upstream.Code != 11140 {
			return
		}
		state, code = "Invalid", "upstream_account_restricted"
	case http.StatusPaymentRequired:
		state, code = "Exhausted", "upstream_quota_exhausted"
		ready = retryDeadline(upstream.RetryAfter, now, 0)
	case http.StatusTooManyRequests:
		state, code = "RateLimited", "upstream_rate_limited"
		ready = retryDeadline(upstream.RetryAfter, now, time.Minute)
	case http.StatusServiceUnavailable:
		state, code = "Error", "upstream_unavailable"
		ready = retryDeadline(upstream.RetryAfter, now, 20*time.Second)
	default:
		return
	}
	if err := g.Store.MarkAccountHealth(ctx, account, state, code, ready); err != nil {
		g.Logger.Warn("account_health_write_failed", "region", account.Region)
	}
}

func retryDeadline(value string, now time.Time, fallback time.Duration) time.Time {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > 1<<62-now.Unix() {
			seconds = 1<<62 - now.Unix()
		}
		return time.Unix(now.Unix()+seconds, 0)
	}
	if t, err := http.ParseTime(value); err == nil && t.After(now) {
		return t
	}
	if fallback == 0 {
		return time.Time{}
	}
	return now.Add(fallback)
}

func coolingError(ready, now time.Time) *APIError {
	retry := ""
	if !ready.IsZero() {
		retry = strconv.FormatInt(max(1, ready.Unix()-now.Unix()), 10)
	}
	return &APIError{Status: 429, Type: "rate_limit_error", Code: "account_cooling", Message: "eligible account is temporarily limited", RetryAfter: retry}
}
