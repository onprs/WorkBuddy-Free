package gate

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/scheduler"
)

var errNoAccount = &APIError{Status: 503, Type: "server_error", Code: "no_available_account", Message: "no active WorkBuddy credential is configured for this request"}
var errNoModel = &APIError{Status: 404, Type: "invalid_request_error", Code: "model_not_found", Message: "model is disabled or not available to the configured accounts"}
var errStore = &APIError{Status: 500, Type: "server_error", Code: "storage_error", Message: "gateway storage is unavailable"}

func (g *Gateway) selectAccount(ctx context.Context, request *http.Request, keyID, model string) (credential.Credential, func(), error) {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return credential.Credential{}, nil, errStore
	}
	settings := g.Settings()
	now := time.Now()
	candidates := make([]scheduler.Candidate, 0, len(accounts))
	var eligible, confirmed bool
	var catalogErr error
	for _, account := range accounts {
		state := states[account.ID]
		status := EffectiveStatus(account, state, now)
		if status == "Invalid" || status == "Disabled" || (status == "Expired" && account.RefreshToken == "") || (status == "Exhausted" && state.ReadyAt == 0) {
			continue
		}
		eligible = true
		ready := time.Time{}
		if state.ReadyAt > now.Unix() {
			ready = time.Unix(state.ReadyAt, 0)
			// 保留冷却时间；不在受限期间预探测模型目录。
			if cached, ok := g.cachedModels(account); ok && !hasModel(cached.models, model) {
				continue
			}
		} else {
			models, _, err := g.accountModels(ctx, account, false)
			if err != nil {
				catalogErr = err
				continue
			}
			confirmed = true
			if !hasModel(models, model) {
				continue
			}
		}
		candidates = append(candidates, scheduler.Candidate{ID: account.ID, ReadyAt: ready})
	}
	if len(candidates) == 0 {
		if eligible && !confirmed && catalogErr != nil {
			return credential.Credential{}, nil, mapProviderError(catalogErr)
		}
		if confirmed {
			return credential.Credential{}, nil, errNoModel
		}
		return credential.Credential{}, nil, errNoAccount
	}
	key := sessionKey(request, keyID)
	id, release, retryAt, err := g.scheduler.Acquire(time.Now(), candidates, key, scheduler.Limits{Strategy: settings.Strategy, Global: settings.GlobalConcurrency, Account: settings.AccountConcurrency})
	if errors.Is(err, scheduler.ErrCapacity) {
		return credential.Credential{}, nil, &APIError{Status: 429, Type: "rate_limit_error", Code: "concurrency_limit", Message: "gateway concurrency limit reached"}
	}
	if errors.Is(err, scheduler.ErrCooling) {
		return credential.Credential{}, nil, coolingError(retryAt)
	}
	if err != nil {
		return credential.Credential{}, nil, errNoAccount
	}
	// 目录读取可能刷新了凭据，或管理端刚禁用了账号。发送前复核当前记录。
	account, err := g.Store.GetAccount(id)
	if err != nil || !account.Enabled {
		release()
		return credential.Credential{}, nil, errNoAccount
	}
	return account, release, nil
}

func clientSessionSeed(request *http.Request) (string, *APIError) {
	if len(request.Header.Values("X-Session-ID")) > 1 || len(request.Header.Get("X-Session-ID")) > 256 {
		return "", &APIError{Status: 400, Type: "invalid_request_error", Code: "invalid_session_id", Message: "X-Session-ID must be a single value of at most 256 bytes"}
	}
	if value := strings.TrimSpace(request.Header.Get("X-Session-ID")); value != "" {
		return value, nil
	}
	if len(request.Header.Values("X-Conversation-ID")) > 1 || len(request.Header.Get("X-Conversation-ID")) > 256 {
		return "", &APIError{Status: 400, Type: "invalid_request_error", Code: "invalid_session_id", Message: "X-Conversation-ID must be a single value of at most 256 bytes"}
	}
	return strings.TrimSpace(request.Header.Get("X-Conversation-ID")), nil
}

func sessionKey(request *http.Request, keyID string) [32]byte {
	value, err := clientSessionSeed(request)
	if err != nil || value == "" {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(keyID + "\x00" + value))
}
