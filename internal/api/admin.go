package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
	"github.com/onprs/workbuddy-free/internal/transport"
)

func (s *Server) adminRoute(w http.ResponseWriter, r *http.Request) {
	p := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api"), "/")
	parts := strings.Split(p, "/")
	switch parts[0] {
	case "accounts":
		s.accountsRoute(w, r, parts)
	case "oauth":
		s.oauthRoute(w, r, parts)
	case "keys":
		s.keysRoute(w, r, parts)
	case "models":
		s.modelsRoute(w, r, parts)
	case "settings":
		s.settingsRoute(w, r)
	case "proxies":
		s.proxiesRoute(w, r, parts)
	case "logs":
		s.logsRoute(w, r)
	case "dashboard":
		s.dashboardRoute(w, r)
	case "metrics":
		s.metricsRoute(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "未找到管理接口")
	}
}

func (s *Server) accountsRoute(w http.ResponseWriter, r *http.Request, p []string) {
	ctx := r.Context()
	if len(p) >= 3 && p[1] == "oauth" {
		s.oauthRoute(w, r, p)
		return
	}
	if len(p) == 2 && p[1] == "export" && r.Method == http.MethodPost {
		var b struct {
			IDs      []string `json:"ids"`
			Password string   `json:"password"`
		}
		if e := decodeJSON(w, r, &b, 64<<10); e != nil {
			return
		}
		if len(b.IDs) > 100 || (s.Auth != nil && s.Auth.AuthRequired() && !s.Auth.ConfirmPassword(r.Context(), b.Password)) {
			writeJSONError(w, 403, "confirmation_failed", "管理员密码验证失败")
			return
		}
		items := make([]credential.Credential, 0, len(b.IDs))
		for _, id := range b.IDs {
			a, e := s.Store.GetAccount(id)
			if e != nil {
				writeJSONError(w, 404, "not_found", "导出账号不存在")
				return
			}
			items = append(items, a)
		}
		writeJSON(w, 200, map[string]any{"version": 1, "accounts": items})
		return
	}
	if len(p) == 2 && p[1] == "checkin" && r.Method == http.MethodPost {
		var b struct {
			ID      string `json:"id"`
			Welfare bool   `json:"welfare"`
		}
		if e := decodeJSON(w, r, &b, 16<<10); e != nil {
			return
		}
		if strings.TrimSpace(b.ID) == "" {
			writeJSONError(w, 400, "invalid_request", "缺少账号 ID")
			return
		}
		var (
			res gate.CheckinActionResult
			e   error
		)
		if b.Welfare {
			res, e = s.Gateway.RunWelfareAccount(ctx, b.ID)
		} else {
			res, e = s.Gateway.CheckinAccount(ctx, b.ID)
		}
		if e != nil {
			if res.Message != "" {
				writeJSON(w, 200, map[string]any{"ok": false, "outcome": res.Outcome, "message": res.Message})
				return
			}
			if errors.Is(e, gate.ErrCheckinBusy) {
				writeJSON(w, 200, map[string]any{"ok": false, "outcome": "busy", "message": "该账号正在签到中，请稍候"})
				return
			}
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": res})
		return
	}
	if len(p) == 1 && r.Method == http.MethodGet {
		accounts, states, err := s.Store.AccountSnapshot(ctx)
		if err != nil {
			apiError(w, err)
			return
		}
		checkins, err := s.Store.AccountCheckins(ctx)
		if err != nil {
			apiError(w, err)
			return
		}
		usages, err := s.Store.AccountUsage(ctx)
		if err != nil {
			apiError(w, err)
			return
		}
		_, concurrency := s.Gateway.Concurrency()
		now := time.Now()
		nowMS := now.UnixMilli()
		out := make([]map[string]any, 0, len(accounts))
		for _, a := range accounts {
			m := map[string]any{
				"id": a.ID, "region": a.Region, "nickname": a.Nickname, "uid": a.UID,
				"enterprise": strings.TrimSpace(a.EnterpriseID) != "", "note": a.Note,
				"access_token": a.Public().AccessToken, "enabled": a.Enabled, "proxy_id": a.ProxyID,
				"requests": int64(0), "concurrency": concurrency[a.ID],
			}
			if a.Group != "" {
				m["group"] = a.Group
			}
			if len(a.Tags) > 0 {
				m["tags"] = a.Tags
			}
			if a.ExpiresAt > 0 {
				m["expires_at"] = time.Unix(a.ExpiresAt, 0).UTC()
			}
			if u, ok := usages[a.ID]; ok {
				m["requests"] = u.Requests
				if u.TotalTokens != nil {
					m["tokens"] = *u.TotalTokens
				}
				if u.LastUsedAt != nil {
					m["last_used_at"] = u.LastUsedAt
				}
			}
			st := states[a.ID]
			m["status"] = gate.EffectiveStatus(a, st, now)
			if st.Plan != "" {
				m["plan"] = st.Plan
			}
			if st.LastError != "" {
				m["last_error"] = st.LastError
			}
			if st.LastRefreshAt > 0 {
				m["last_refresh_at"] = time.Unix(st.LastRefreshAt, 0).UTC()
			}
			if st.QuotaRemaining != nil {
				m["quota_remaining"] = st.QuotaRemaining
			}
			if st.QuotaTotal != nil {
				m["quota_total"] = st.QuotaTotal
			}
			if st.QuotaUnit != "" {
				m["quota_unit"] = st.QuotaUnit
			}
			if st.QuotaResetAt > 0 {
				m["quota_reset_at"] = time.Unix(st.QuotaResetAt, 0).UTC()
			}
			ck := gate.EffectiveCheckinView(a, checkins[a.ID], now)
			m["checkin_day"] = ck.PlanDay
			m["checkin_status"] = ck.Status
			m["checkin_attempts"] = ck.Attempts
			if ck.StreakDays > 0 {
				m["checkin_streak"] = ck.StreakDays
			}
			if ck.Credit != nil {
				m["checkin_credit"] = ck.Credit
			}
			if ck.LastAt > 0 {
				m["checkin_last_at"] = time.UnixMilli(ck.LastAt).UTC()
			}
			if ck.Status == "pending" && ck.Attempts == 0 && ck.FirstAt > nowMS {
				m["checkin_next_at"] = time.UnixMilli(ck.FirstAt).UTC()
			} else if ck.Status == "failed" && ck.Attempts == 1 && !ck.RetryEnd && ck.RetryAt > nowMS {
				m["checkin_next_at"] = time.UnixMilli(ck.RetryAt).UTC()
			}
			if ck.Message != "" {
				m["checkin_message"] = ck.Message
			}
			out = append(out, m)
		}
		writeJSON(w, 200, map[string]any{"items": out})
		return
	}
	if len(p) == 2 && p[1] == "import" && r.Method == http.MethodPost {
		raw, e := readLimited(w, r, maxImportBody)
		if e != nil {
			var maxErr *http.MaxBytesError
			if errors.As(e, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "导入内容超过 16 MiB 限制")
			} else {
				writeJSONError(w, http.StatusBadRequest, "invalid_request", "无法读取导入内容")
			}
			return
		}
		var env struct {
			Region     string          `json:"region"`
			Credential json.RawMessage `json:"credential"`
		}
		source := raw
		if json.Unmarshal(raw, &env) == nil && len(env.Credential) > 0 && string(env.Credential) != "null" {
			source = env.Credential
		} else {
			var obj map[string]json.RawMessage
			if json.Unmarshal(raw, &obj) == nil {
				_ = json.Unmarshal(obj["region"], &env.Region)
				delete(obj, "region")
				if encoded, e := json.Marshal(obj); e == nil {
					source = encoded
				}
			}
		}
		results := credential.ParseBatch(source, env.Region)
		preview := r.URL.Query().Get("preview") == "1"
		items := make([]map[string]any, 0, len(results))
		ok := 0
		for _, x := range results {
			status := "new"
			it := map[string]any{"index": x.Index}
			if x.Credential == nil {
				status = "failed"
				it["error"] = "凭据格式无效"
			} else {
				a := *x.Credential
				existing, lookupErr := s.Store.GetAccount(a.ID)
				if lookupErr == nil {
					status = "update"
					a.Enabled = existing.Enabled
				} else if !errors.Is(lookupErr, sql.ErrNoRows) {
					status = "failed"
					it["error"] = "账号状态查询失败"
					it["status"] = status
					items = append(items, it)
					continue
				}
				it["account"] = a.Public()
				if !preview {
					if e := s.Store.SaveAccount(a); e != nil {
						status = "failed"
						it["error"] = "账号保存失败"
					} else {
						if s.Gateway != nil {
							s.Gateway.InvalidateCatalog(a.ID)
						}
						status = "imported"
						ok++
					}
				} else {
					ok++
				}
			}
			it["status"] = status
			items = append(items, it)
		}
		writeJSON(w, 200, map[string]any{"succeeded": ok, "failed": len(items) - ok, "items": items})
		return
	}
	if len(p) == 1 && r.Method == http.MethodPatch {
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSONError(w, 400, "invalid_request", "缺少账号 ID")
			return
		}
		var b store.AccountPatch
		if e := decodeJSON(w, r, &b, 64<<10); e != nil {
			return
		}
		if e := s.Store.PatchAccount(ctx, id, b); e != nil {
			apiError(w, e)
			return
		}
		s.Gateway.InvalidateCatalog(id)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if len(p) == 2 && p[1] == "batch" && r.Method == http.MethodPost {
		var b struct {
			IDs    []string `json:"ids"`
			Action string   `json:"action"`
		}
		if e := decodeJSON(w, r, &b, 64<<10); e != nil {
			return
		}
		if len(b.IDs) > 100 {
			writeJSONError(w, 400, "too_many", "一次最多处理 100 个账号")
			return
		}
		items := make([]map[string]any, 0, len(b.IDs))
		ok := 0
		for _, id := range b.IDs {
			var (
				e      error
				detail string
			)
			switch b.Action {
			case "enable", "disable":
				v := b.Action == "enable"
				e = s.Store.PatchAccount(ctx, id, store.AccountPatch{Enabled: &v})
			case "delete":
				e = s.Store.DeleteAccount(id)
			case "check":
				e = s.Gateway.CheckAccount(ctx, id)
			case "refresh":
				e = s.Gateway.RefreshAccount(ctx, id)
			case "quota":
				e = s.Gateway.RefreshQuota(ctx, id)
			case "checkin":
				var res gate.CheckinActionResult
				res, e = s.Gateway.CheckinAccount(ctx, id)
				detail = res.Message
			case "welfare":
				var res gate.CheckinActionResult
				res, e = s.Gateway.RunWelfareAccount(ctx, id)
				detail = res.Message
			default:
				writeJSONError(w, 400, "invalid_action", "批量操作无效")
				return
			}
			status := "success"
			item := map[string]any{"id": id, "status": status}
			if detail != "" {
				item["message"] = detail
			}
			if e != nil {
				item["status"] = "failed"
				if detail != "" {
					item["error"] = detail
				} else if errors.Is(e, gate.ErrCheckinBusy) {
					item["error"] = "正在签到中"
				} else {
					item["error"] = "操作失败"
				}
			} else {
				if b.Action == "enable" || b.Action == "disable" || b.Action == "delete" {
					s.Gateway.InvalidateCatalog(id)
				}
				if b.Action == "delete" {
					s.Gateway.UnbindAccount(id)
				}
				ok++
			}
			items = append(items, item)
		}
		writeJSON(w, 200, map[string]any{"succeeded": ok, "failed": len(items) - ok, "items": items})
		return
	}
	if len(p) == 1 && r.Method == http.MethodPost {
		writeJSONError(w, 400, "invalid_action", "账号操作无效")
		return
	}
	writeJSONError(w, 405, "method_not_allowed", "不支持此请求方法")
}

func (s *Server) oauthRoute(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) > 0 && p[0] == "oauth" {
		p = append([]string{"accounts"}, p...)
	}
	var proxyID string
	if s.Gateway != nil {
		proxyID = s.Gateway.Settings().GlobalProxyID
	}
	switch {
	case len(p) >= 3 && p[1] == "oauth" && p[2] == "start" && r.Method == http.MethodPost:
		var b struct {
			Region     string `json:"region"`
			ForceLogin bool   `json:"force_login"`
		}
		if e := decodeJSON(w, r, &b, 4096); e != nil {
			return
		}
		ctx := transport.WithProxy(r.Context(), proxyID)
		login, e := s.Provider.StartLoginWithOptions(ctx, b.Region, provider.LoginOptions{ForceLogin: b.ForceLogin})
		if e != nil {
			s.logWarn("oauth_start_failed", "region", b.Region, "error", e.Error())
			apiError(w, e)
			return
		}
		writeJSON(w, 200, login)
	case len(p) >= 4 && p[1] == "oauth" && p[3] == "poll" && r.Method == http.MethodPost:
		ctx := transport.WithProxy(r.Context(), proxyID)
		a, pending, e := s.Provider.StageLogin(ctx, p[2])
		if e != nil {
			s.logWarn("oauth_poll_failed", "session_id", p[2], "error", e.Error())
			writeJSON(w, 200, map[string]any{"status": "failed", "message": oauthErrorMessage(e)})
			return
		}
		if pending {
			writeJSON(w, 200, map[string]any{"status": "pending"})
			return
		}
		existing, lookupErr := s.Store.GetAccount(a.ID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			s.logWarn("oauth_lookup_failed", "account_id", a.ID, "error", lookupErr.Error())
			writeJSON(w, 200, map[string]any{"status": "failed", "message": "查询现有账号失败，请重试"})
			return
		}
		payload := map[string]any{
			"status":  "confirm",
			"exists":  lookupErr == nil,
			"account": a.Public(),
		}
		if lookupErr == nil {
			payload["existing"] = existing.Public()
		}
		writeJSON(w, 200, payload)
	case len(p) >= 4 && p[1] == "oauth" && p[3] == "confirm" && r.Method == http.MethodPost:
		a, e := s.Provider.PeekPendingLogin(p[2])
		if e != nil {
			if errors.Is(e, provider.ErrLoginPending) {
				writeJSON(w, 200, map[string]any{"status": "pending"})
				return
			}
			s.logWarn("oauth_confirm_failed", "session_id", p[2], "error", e.Error())
			writeJSON(w, 200, map[string]any{"status": "failed", "message": oauthErrorMessage(e)})
			return
		}
		_, lookupErr := s.Store.GetAccount(a.ID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			s.logWarn("oauth_confirm_lookup_failed", "account_id", a.ID, "error", lookupErr.Error())
			writeJSON(w, 200, map[string]any{"status": "failed", "message": "查询现有账号失败，请重试"})
			return
		}
		updated := lookupErr == nil
		if e = s.Store.SaveAccount(*a); e != nil {
			s.logWarn("oauth_save_failed", "account_id", a.ID, "error", e.Error())
			writeJSON(w, 200, map[string]any{"status": "failed", "message": "账号保存失败，请重试"})
			return
		}
		s.Provider.CompleteLogin(p[2])
		if s.Gateway != nil {
			s.Gateway.InvalidateCatalog(a.ID)
		}
		s.logInfo("oauth_account_imported", "account_id", a.ID, "region", a.Region, "updated", updated)
		writeJSON(w, 200, map[string]any{"status": "success", "updated": updated, "account": a.Public()})
	case len(p) >= 4 && p[1] == "oauth" && p[3] == "cancel" && r.Method == http.MethodPost:
		cancelled := s.Provider.CancelLogin(p[2])
		writeJSON(w, 200, map[string]any{"ok": true, "cancelled": cancelled})
	default:
		writeJSONError(w, 404, "not_found", "未找到授权接口")
	}
}

func (s *Server) logInfo(msg string, args ...any) {
	if s.Gateway != nil && s.Gateway.Logger != nil {
		s.Gateway.Logger.Info(msg, args...)
	}
}

func (s *Server) logWarn(msg string, args ...any) {
	if s.Gateway != nil && s.Gateway.Logger != nil {
		s.Gateway.Logger.Warn(msg, args...)
	}
}

func oauthErrorMessage(err error) string {
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		if upstream.Code != 0 {
			return "官方授权服务返回异常（业务码 " + strconv.Itoa(upstream.Code) + "），请重试"
		}
		if upstream.StatusCode != 0 {
			return "官方授权服务返回 HTTP " + strconv.Itoa(upstream.StatusCode) + "，请重试"
		}
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "not found"):
		return "授权会话已失效或已过期，请重新创建授权链接"
	case strings.Contains(msg, "expired"):
		return "授权会话已过期，请重新创建授权链接"
	case strings.Contains(msg, "consumed"):
		return "授权会话已使用，请重新创建授权链接"
	case strings.Contains(msg, "account response") || strings.Contains(msg, "OAuth token") || strings.Contains(msg, "normalized"):
		return "官方返回的账号凭据不完整，请重新授权"
	default:
		return "授权检查失败，请检查网络或代理设置后重试"
	}
}

func (s *Server) keysRoute(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) == 1 && r.Method == http.MethodGet {
		items, e := s.Store.ListAPIKeys()
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if len(p) == 1 && r.Method == http.MethodPost {
		var b struct {
			Note           string   `json:"note"`
			AllowedRegions []string `json:"allowed_regions"`
			AllowedGroups  []string `json:"allowed_groups"`
		}
		if e := decodeJSON(w, r, &b, 4096); e != nil {
			return
		}
		k, secret, e := s.Store.CreateAPIKeyWithScope(b.Note, store.APIKeyScope{
			AllowedRegions: b.AllowedRegions,
			AllowedGroups:  b.AllowedGroups,
		})
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 201, map[string]any{"item": k, "key": secret})
		return
	}
	if len(p) == 3 && p[2] == "usage" && r.Method == http.MethodGet {
		f := logFilter(r)
		f.KeyID = p[1]
		u, e := s.Store.UsageSummary(r.Context(), f)
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, u)
		return
	}
	if len(p) == 2 && r.Method == http.MethodPatch {
		var b store.APIKeyPatch
		if e := decodeJSON(w, r, &b, 4096); e != nil {
			return
		}
		if e := s.Store.PatchAPIKey(r.Context(), p[1], b); e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if len(p) == 2 && r.Method == http.MethodDelete {
		if e := s.Store.DeleteAPIKey(p[1]); e != nil {
			apiError(w, e)
			return
		}
		w.WriteHeader(204)
		return
	}
	writeJSONError(w, 405, "method_not_allowed", "不支持此请求方法")
}

func (s *Server) modelsRoute(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) == 1 && r.Method == http.MethodGet {
		items, _, _, e := s.Gateway.Catalog(r.Context(), false)
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if len(p) == 2 && p[1] == "refresh" && r.Method == http.MethodPost {
		items, _, fail, e := s.Gateway.Catalog(r.Context(), true)
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items, "failed": fail})
		return
	}
	if len(p) == 1 && r.Method == http.MethodPatch {
		var b struct {
			ID      string  `json:"id"`
			Alias   *string `json:"alias"`
			Enabled *bool   `json:"enabled"`
		}
		if e := decodeJSON(w, r, &b, 4096); e != nil {
			return
		}
		if b.ID == "" {
			writeJSONError(w, 400, "invalid_request", "缺少模型 ID")
			return
		}
		rules := s.Gateway.Rules()
		rule := store.ModelRule{ID: b.ID, Enabled: true}
		for _, x := range rules {
			if x.ID == b.ID {
				rule = x
			}
		}
		if b.Alias != nil {
			rule.Alias = strings.TrimSpace(*b.Alias)
			if rule.Alias != "" && rule.Alias != b.ID {
				models, _, _, e := s.Gateway.Catalog(r.Context(), false)
				if e != nil {
					apiError(w, e)
					return
				}
				for _, model := range models {
					if model.ID == rule.Alias {
						writeJSONError(w, 409, "alias_conflict", "别名不能与上游模型 ID 冲突")
						return
					}
				}
			}
		}
		if b.Enabled != nil {
			rule.Enabled = *b.Enabled
		}
		if e := s.Gateway.SetModelRule(r.Context(), rule); e != nil {
			if errors.Is(e, store.ErrAliasConflict) {
				writeJSONError(w, 409, "alias_conflict", e.Error())
				return
			}
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if len(p) == 2 && p[1] == "test" && r.Method == http.MethodPost {
		var b struct {
			Model string `json:"model"`
		}
		if e := decodeJSON(w, r, &b, 4096); e != nil {
			return
		}
		if strings.TrimSpace(b.Model) == "" {
			writeJSONError(w, 400, "invalid_model", "缺少模型 ID")
			return
		}
		prompt, _ := json.Marshal(map[string]any{"model": b.Model, "messages": []map[string]string{{"role": "user", "content": "Reply with OK."}}, "max_tokens": 8, "stream": false})
		rec := httptest.NewRecorder()
		requestID, err := newRequestID()
		if err != nil {
			writeJSONError(w, 500, "request_id_error", "无法创建测试请求")
			return
		}
		started := time.Now()
		s.Gateway.Chat(rec, r.WithContext(r.Context()), requestID, "", prompt)
		latency := time.Since(started).Milliseconds()
		if rec.Code < 200 || rec.Code >= 300 {
			writeJSON(w, 200, map[string]any{"ok": false, "latency_ms": latency, "error": "模型测试请求失败"})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "latency_ms": latency})
		return
	}
	writeJSONError(w, 405, "method_not_allowed", "不支持此请求方法")
}

func (s *Server) settingsRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.Gateway.Settings())
		return
	}
	if r.Method != http.MethodPatch {
		writeJSONError(w, 405, "method_not_allowed", "不支持此请求方法")
		return
	}
	var patch map[string]json.RawMessage
	if e := decodeJSON(w, r, &patch, 16<<10); e != nil {
		return
	}
	probe := s.Gateway.Settings()
	for k, x := range patch {
		one := map[string]json.RawMessage{k: x}
		b, err := json.Marshal(one)
		if err != nil {
			writeJSONError(w, 400, "invalid_settings", "设置字段格式无效")
			return
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if dec.Decode(&probe) != nil {
			writeJSONError(w, 400, "invalid_settings", "设置字段格式无效或包含未知字段")
			return
		}
	}
	settings, e := s.Gateway.ChangeSettings(r.Context(), func(v *store.Settings) {
		for k, x := range patch {
			one := map[string]json.RawMessage{k: x}
			b, _ := json.Marshal(one)
			_ = json.Unmarshal(b, v)
		}
	})
	if e != nil {
		if validateErr := settings.Validate(); validateErr != nil {
			writeJSONError(w, 400, "invalid_settings", validateErr.Error())
			return
		}
		apiError(w, e)
		return
	}
	writeJSON(w, 200, settings)
}

func (s *Server) proxiesRoute(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) == 1 && r.Method == http.MethodGet {
		v, e := s.Store.ListProxies(r.Context())
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"items": v})
		return
	}
	if len(p) == 3 && p[2] == "test" && r.Method == http.MethodPost {
		proxy, e := s.Store.GetProxy(r.Context(), p[1])
		if e != nil {
			apiError(w, e)
			return
		}
		ctx, cancel := context.WithTimeout(transport.WithProxy(r.Context(), proxy.ID), 15*time.Second)
		defer cancel()
		d, e := s.Provider.TestProxy(ctx)
		status := 200
		if e != nil {
			status = 502
		}
		writeJSON(w, 200, map[string]any{"status": status, "latency_ms": d.Milliseconds()})
		return
	}
	if len(p) == 1 && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
		var b struct {
			ID   string  `json:"id"`
			Name *string `json:"name"`
			URL  *string `json:"url"`
		}
		if e := decodeJSON(w, r, &b, 8192); e != nil {
			return
		}
		if b.URL != nil && strings.Contains(*b.URL, "***") {
			b.URL = nil
		}
		if b.URL != nil {
			if e := transport.ValidateProxyURL(*b.URL); e != nil {
				writeJSONError(w, 400, "invalid_proxy", "代理地址无效")
				return
			}
		}
		item, e := s.Store.SaveProxy(r.Context(), b.ID, b.Name, b.URL)
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, item.Public())
		return
	}
	if len(p) == 2 && r.Method == http.MethodPatch {
		var b struct {
			Name *string `json:"name"`
			URL  *string `json:"url"`
		}
		if e := decodeJSON(w, r, &b, 8192); e != nil {
			return
		}
		if b.URL != nil && strings.Contains(*b.URL, "***") {
			b.URL = nil
		}
		if b.URL != nil {
			if e := transport.ValidateProxyURL(*b.URL); e != nil {
				writeJSONError(w, 400, "invalid_proxy", "代理地址无效")
				return
			}
		}
		item, e := s.Store.SaveProxy(r.Context(), p[1], b.Name, b.URL)
		if e != nil {
			apiError(w, e)
			return
		}
		writeJSON(w, 200, item.Public())
		return
	}
	if len(p) == 2 && r.Method == http.MethodDelete {
		if e := s.Store.DeleteProxy(r.Context(), p[1]); e != nil {
			apiError(w, e)
			return
		}
		w.WriteHeader(204)
		return
	}
	writeJSONError(w, 405, "method_not_allowed", "不支持此请求方法")
}

func (s *Server) logsRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "不支持此请求方法")
		return
	}
	f := logFilter(r)
	items, total, e := s.Store.QueryRequestLogs(r.Context(), f)
	if e != nil {
		apiError(w, e)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total})
}
func logFilter(r *http.Request) store.LogFilter {
	q := r.URL.Query()
	f := store.LogFilter{Limit: 100}
	f.AccountID = q.Get("account_id")
	if f.AccountID == "" {
		f.AccountID = q.Get("account")
	}
	f.Model = q.Get("model")
	if n, e := strconv.Atoi(q.Get("limit")); e == nil && n > 0 {
		f.Limit = min(n, 500)
	}
	if n, e := strconv.Atoi(q.Get("offset")); e == nil && n >= 0 {
		f.Offset = n
	}
	if n, e := strconv.Atoi(q.Get("status")); e == nil {
		f.Status = n
	}
	if t, e := time.Parse(time.RFC3339, q.Get("from")); e == nil {
		f.From = t
	}
	if t, e := time.Parse(time.RFC3339, q.Get("to")); e == nil {
		f.To = t
	}
	return f
}
func (s *Server) metricsRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "不支持此请求方法")
		return
	}
	summary, err := s.runtimeMetrics(r.Context())
	if err != nil {
		apiError(w, err)
		return
	}
	if s.Gateway != nil {
		_, perAccount := s.Gateway.Concurrency()
		summary["account_concurrency"] = perAccount
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) dashboardRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "不支持此请求方法")
		return
	}
	f := logFilter(r)
	now := time.Now()
	f.From = gate.StartOfCheckinDay(now)
	u, e := s.Store.UsageSummary(r.Context(), f)
	if e != nil {
		apiError(w, e)
		return
	}
	b, e := s.Store.UsageBreakdown(r.Context(), f)
	if e != nil {
		apiError(w, e)
		return
	}
	accounts, states, e := s.Store.AccountSnapshot(r.Context())
	if e != nil {
		apiError(w, e)
		return
	}
	con, total := s.Gateway.Concurrency()
	remaining := 0.0
	unit := ""
	unitConflict := false
	available := 0
	covered := 0
	for _, a := range accounts {
		if !a.Enabled || gate.EffectiveStatus(a, states[a.ID], now) != "Active" {
			continue
		}
		available++
		st := states[a.ID]
		if st.QuotaRemaining == nil || st.QuotaUnit == "" {
			continue
		}
		if unit == "" {
			unit = st.QuotaUnit
		} else if unit != st.QuotaUnit {
			unitConflict = true
		}
		covered++
		remaining += *st.QuotaRemaining
	}
	var quota any
	if covered > 0 && unit != "" && !unitConflict {
		quota = remaining
	}
	failed, qerr := s.Store.QueryRecentFailedRequestLogs(r.Context(), f.From, 5)
	if qerr != nil {
		apiError(w, qerr)
		return
	}
	metadata := make([]credential.Metadata, 0, len(accounts))
	for _, account := range accounts {
		metadata = append(metadata, account.Public())
	}
	out := map[string]any{"accounts_available": available, "accounts_total": len(accounts), "quota_covered_accounts": covered, "concurrency": con, "requests": u.Requests, "trend": b.Trend, "models": b.Models, "errors": failed, "accounts": metadata, "states": states, "account_concurrency": total}
	if u.InputTokens != nil {
		out["input_tokens"] = u.InputTokens
	}
	if u.OutputTokens != nil {
		out["output_tokens"] = u.OutputTokens
	}
	if u.TotalTokens != nil {
		out["total_tokens"] = u.TotalTokens
	}
	if u.SuccessRate != nil {
		out["success_rate"] = u.SuccessRate
	}
	if u.AverageTTFTMS != nil {
		out["average_ttft_ms"] = u.AverageTTFTMS
	}
	if quota != nil {
		out["quota_remaining"] = quota
		out["quota_unit"] = unit
	}
	writeJSON(w, 200, out)
}

func apiError(w http.ResponseWriter, err error) {
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		message := "上游请求失败"
		if upstream.Code != 0 {
			message += "（业务码 " + strconv.Itoa(upstream.Code) + "）"
		}
		writeJSONError(w, http.StatusBadGateway, "upstream_error", message)
		return
	}
	status := http.StatusInternalServerError
	code, msg := "internal_error", "管理操作失败"
	if errors.Is(err, sql.ErrNoRows) {
		status = 404
		code = "not_found"
		msg = "未找到对应记录"
	} else if errors.Is(err, store.ErrProxyInUse) {
		status = 409
		code = "proxy_in_use"
		msg = err.Error()
	} else if errors.Is(err, store.ErrProxyMissing) {
		status = 400
		code = "proxy_missing"
		msg = err.Error()
	} else if errors.Is(err, context.Canceled) {
		status = 499
		code = "canceled"
		msg = "请求已取消"
	} else {
		status = 400
		code = "invalid_request"
		msg = "管理请求无效"
	}
	writeJSONError(w, status, code, msg)
}
