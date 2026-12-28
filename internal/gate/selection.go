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
var errNoImageSupport = &APIError{Status: 400, Type: "invalid_request_error", Code: "unsupported_content", Message: "the selected model does not support image input"}
var errStore = &APIError{Status: 500, Type: "server_error", Code: "storage_error", Message: "gateway storage is unavailable"}

func (g *Gateway) selectAccount(ctx context.Context, request *http.Request, keyID, model string, requireImages bool, exclude map[string]struct{}) (credential.Credential, func(), int, error) {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return credential.Credential{}, nil, 0, errStore
	}
	settings := g.Settings()
	scope := g.Store.APIKeyScope(keyID)
	now := g.now()
	candidates := make([]scheduler.Candidate, 0, len(accounts))
	var eligible, confirmed, imageRejected bool
	var catalogErr error
	for _, account := range accounts {
		if !scope.Allows(account) {
			continue
		}
		if _, excluded := exclude[account.ID]; excluded {
			continue
		}
		state := states[account.ID]
		status := EffectiveStatus(account, state, now)
		if status == "Invalid" || status == "Disabled" || (status == "Expired" && account.RefreshToken == "") || (status == "Exhausted" && state.ReadyAt == 0) {
			continue
		}
		if g.isModelBlocked(account.ID, model, now) {
			eligible = true
			confirmed = true
			continue
		}
		eligible = true
		ready := time.Time{}
		if state.ReadyAt > now.Unix() {
			ready = time.Unix(state.ReadyAt, 0)
			// 保留冷却时间；不在受限期间预探测模型目录。
			if cached, ok := g.cachedModels(account); ok {
				meta, found := findModel(cached.models, model)
				if !found {
					continue
				}
				if requireImages && meta.SupportsImages != nil && !*meta.SupportsImages {
					imageRejected = true
					continue
				}
			}
		} else {
			models, _, err := g.accountModels(ctx, account, false)
			if err != nil {
				catalogErr = err
				continue
			}
			confirmed = true
			meta, found := findModel(models, model)
			if !found {
				continue
			}
			if requireImages && meta.SupportsImages != nil && !*meta.SupportsImages {
				imageRejected = true
				continue
			}
		}
		candidates = append(candidates, scheduler.Candidate{
			ID:             account.ID,
			ReadyAt:        ready,
			Exhausted:      status == "Exhausted",
			QuotaRemaining: state.QuotaRemaining,
			QuotaResetAt:   state.QuotaResetAt,
		})
	}
	if len(candidates) == 0 {
		if imageRejected {
			return credential.Credential{}, nil, 0, errNoImageSupport
		}
		if eligible && !confirmed && catalogErr != nil {
			return credential.Credential{}, nil, 0, mapProviderError(catalogErr)
		}
		if confirmed {
			return credential.Credential{}, nil, 0, errNoModel
		}
		return credential.Credential{}, nil, 0, errNoAccount
	}
	key := sessionKey(request, keyID)
	id, release, retryAt, err := g.scheduler.Acquire(now, candidates, key, scheduler.Limits{
		Strategy:   settings.Strategy,
		StickyMode: settings.StickyMode,
		Global:     settings.GlobalConcurrency,
		Account:    settings.AccountConcurrency,
	})
	if errors.Is(err, scheduler.ErrCapacity) {
		return credential.Credential{}, nil, len(candidates), &APIError{Status: 429, Type: "rate_limit_error", Code: "concurrency_limit", Message: "gateway concurrency limit reached"}
	}
	if errors.Is(err, scheduler.ErrCooling) {
		return credential.Credential{}, nil, len(candidates), coolingError(retryAt, now)
	}
	if err != nil {
		return credential.Credential{}, nil, len(candidates), errNoAccount
	}
	// 目录读取可能刷新了凭据，或管理端刚禁用了账号。发送前从内存快照复核当前记录。
	account, err := g.Store.GetAccount(id)
	if err != nil || !account.Enabled {
		release()
		return credential.Credential{}, nil, len(candidates), errNoAccount
	}
	return account, release, len(candidates), nil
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
