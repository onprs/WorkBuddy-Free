package api

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/adminauth"
	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/gate"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func TestAdminAccountsListMergesStateWithoutCredentials(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/admin.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil { t.Fatal(err) }
	defer db.Close()
	account := credential.Credential{ID:"acct-test", Region:"cn", AccessToken:"admin-test-access-secret", RefreshToken:"admin-test-refresh-secret", DeviceToken:"v3:admin-device-secret-token", Enabled:true}
	if err := db.SaveAccount(account); err != nil { t.Fatal(err) }
	if err := db.MigrateRequestLogs(t.Context()); err != nil { t.Fatal(err) }
	client := provider.New(time.Second)
	gateway := gate.New(db, client, slog.New(slog.NewTextHandler(io.Discard,nil)))
	server := &Server{Store:db, Gateway:gateway, Provider:client}
	req := httptest.NewRequest("GET","/admin/api/accounts",nil)
	response := httptest.NewRecorder()
	server.adminRoute(response,req)
	if response.Code != 200 { t.Fatalf("status=%d body=%s",response.Code,response.Body.String()) }
	body := response.Body.String()
	if strings.Contains(body,account.AccessToken) || strings.Contains(body,account.RefreshToken) || strings.Contains(body,account.DeviceToken) { t.Fatal("account list exposed credential material") }
	for _, required := range []string{`"id":"acct-test"`,`"status":"Active"`,`"requests":0`,`"concurrency":0`} {
		if !strings.Contains(body,required) { t.Fatalf("response missing %s: %s",required,body) }
	}
}

func TestAdminSettingsPatchMergesFields(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/settings.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil { t.Fatal(err) }
	defer db.Close()
	client := provider.New(time.Second)
	gateway := gate.New(db,client,slog.New(slog.NewTextHandler(io.Discard,nil)))
	if err := gateway.LoadConfiguration(t.Context()); err != nil { t.Fatal(err) }
	server := &Server{Store:db,Gateway:gateway,Provider:client}
	req := httptest.NewRequest("PATCH","/admin/api/settings",strings.NewReader(`{"account_concurrency":7}`))
	req.Header.Set("Content-Type","application/json")
	response:=httptest.NewRecorder();server.adminRoute(response,req)
	if response.Code!=200 {t.Fatalf("status=%d body=%s",response.Code,response.Body.String())}
	settings:=gateway.Settings()
	if settings.AccountConcurrency!=7 || settings.GlobalConcurrency!=store.DefaultSettings().GlobalConcurrency {t.Fatalf("settings were not merged: %+v",settings)}
}

func TestAdminSingleCheckinAndOptionalAuthExport(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/checkin_api.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "cn:u1", Region: "cn", UID: "u1", AccessToken: "secret-tok", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		case "/v2/billing/meter/daily-checkin":
			fmt.Fprint(w, `{"code":0,"data":{"credit":100,"streak_days":1}}`)
		case "/billing/meter/get-user-resource-summary":
			fmt.Fprint(w, `{"code":0,"data":{"SubscriptionPackageName":"体验版","Packages":[{"CycleRemainCapacity":"100","CycleTotalCapacity":"100","CapacityUnit":"credits"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	gateway := gate.New(db, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	auth := adminauth.NewWithOptions(db, "", false, false)
	server := &Server{Store: db, Gateway: gateway, Provider: client, Auth: auth}

	req := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/checkin", strings.NewReader(`{"id":"cn:u1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	server.adminRoute(resp, req)
	if resp.Code != 200 || !strings.Contains(resp.Body.String(), `"ok":true`) || !strings.Contains(resp.Body.String(), `"checked"`) {
		t.Fatalf("checkin resp=%d body=%s", resp.Code, resp.Body.String())
	}

	expReq := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/export", strings.NewReader(`{"ids":["cn:u1"]}`))
	expReq.Header.Set("Content-Type", "application/json")
	expResp := httptest.NewRecorder()
	server.adminRoute(expResp, expReq)
	if expResp.Code != 200 || !strings.Contains(expResp.Body.String(), `"secret-tok"`) {
		t.Fatalf("optional auth export resp=%d body=%s", expResp.Code, expResp.Body.String())
	}
}

func makeAdminTestJWT(sub, nickname, iss string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadRaw, _ := json.Marshal(map[string]any{
		"sub":      sub,
		"nickname": nickname,
		"iss":      iss,
		"exp":      time.Now().Add(time.Hour).Unix(),
	})
	return header + "." + base64.RawURLEncoding.EncodeToString(payloadRaw) + ".sig"
}

func TestAdminOAuthTwoStepConfirmAndCancel(t *testing.T) {
	db, err := store.Open(t.TempDir()+"/oauth_api.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveAccount(credential.Credential{ID: "cn:u-exist", Region: "cn", UID: "u-exist", Nickname: "Original", AccessToken: "original-access", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	nextToken := ""
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			fmt.Fprint(w, `{"code":0,"data":{"state":"st-1","authUrl":"https://copilot.tencent.com/login?platform=CLI&state=st-1"}}`)
		case "/v2/plugin/auth/token":
			fmt.Fprintf(w, `{"code":0,"data":{"accessToken":%q,"refreshToken":"rt-new","expiresIn":600,"domain":"www.codebuddy.cn"}}`, nextToken)
		case "/v2/plugin/login/account":
			fmt.Fprint(w, `{"code":12151,"msg":"12151:not choose login account"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	gateway := gate.New(db, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server := &Server{Store: db, Gateway: gateway, Provider: client, Auth: adminauth.NewWithOptions(db, "", false, false)}

	// Flow 1: Existing account detected during poll must not overwrite before confirmation, and cancel discards it.
	nextToken = makeAdminTestJWT("u-exist", "QuickLoginUser", "https://www.codebuddy.cn/auth/realms/copilot")
	startReq := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/start", strings.NewReader(`{"region":"cn","force_login":true}`))
	startResp := httptest.NewRecorder()
	server.adminRoute(startResp, startReq)
	if startResp.Code != 200 {
		t.Fatalf("start status=%d body=%s", startResp.Code, startResp.Body.String())
	}
	var started struct {
		ID      string `json:"id"`
		AuthURL string `json:"auth_url"`
	}
	if err := json.Unmarshal(startResp.Body.Bytes(), &started); err != nil || started.ID == "" || !strings.Contains(started.AuthURL, "force_login=true") {
		t.Fatalf("unexpected start response: %s", startResp.Body.String())
	}

	pollReq := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/"+started.ID+"/poll", nil)
	pollResp := httptest.NewRecorder()
	server.adminRoute(pollResp, pollReq)
	if pollResp.Code != 200 || !strings.Contains(pollResp.Body.String(), `"status":"confirm"`) || !strings.Contains(pollResp.Body.String(), `"exists":true`) {
		t.Fatalf("poll1 body=%s", pollResp.Body.String())
	}
	stillOriginal, err := db.GetAccount("cn:u-exist")
	if err != nil || stillOriginal.AccessToken != "original-access" {
		t.Fatalf("existing account was overwritten before confirm: %#v, err=%v", stillOriginal, err)
	}

	cancelReq := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/"+started.ID+"/cancel", nil)
	cancelResp := httptest.NewRecorder()
	server.adminRoute(cancelResp, cancelReq)
	if cancelResp.Code != 200 || !strings.Contains(cancelResp.Body.String(), `"ok":true`) {
		t.Fatalf("cancel body=%s", cancelResp.Body.String())
	}

	// Flow 2: New account staged on poll and saved only upon confirm.
	nextToken = makeAdminTestJWT("u-qq-new", "QQUser", "https://www.codebuddy.cn/auth/realms/copilot")
	startReq2 := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/start", strings.NewReader(`{"region":"cn"}`))
	startResp2 := httptest.NewRecorder()
	server.adminRoute(startResp2, startReq2)
	if err := json.Unmarshal(startResp2.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}

	pollResp2 := httptest.NewRecorder()
	server.adminRoute(pollResp2, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/"+started.ID+"/poll", nil))
	if pollResp2.Code != 200 || !strings.Contains(pollResp2.Body.String(), `"status":"confirm"`) || !strings.Contains(pollResp2.Body.String(), `"exists":false`) {
		t.Fatalf("poll2 body=%s", pollResp2.Body.String())
	}
	if _, err := db.GetAccount("cn:u-qq-new"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("new account saved prematurely: err=%v", err)
	}

	confirmResp := httptest.NewRecorder()
	server.adminRoute(confirmResp, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/"+started.ID+"/confirm", nil))
	if confirmResp.Code != 200 || !strings.Contains(confirmResp.Body.String(), `"status":"success"`) || !strings.Contains(confirmResp.Body.String(), `"updated":false`) {
		t.Fatalf("confirm body=%s", confirmResp.Body.String())
	}
	saved, err := db.GetAccount("cn:u-qq-new")
	if err != nil || saved.Nickname != "QQUser" || saved.RefreshToken != "rt-new" {
		t.Fatalf("saved=%#v err=%v", saved, err)
	}

	reconfirmResp := httptest.NewRecorder()
	server.adminRoute(reconfirmResp, httptest.NewRequest(http.MethodPost, "/admin/api/accounts/oauth/"+started.ID+"/confirm", nil))
	if reconfirmResp.Code != 200 || !strings.Contains(reconfirmResp.Body.String(), `"status":"failed"`) {
		t.Fatalf("expected consumed session failure, got %s", reconfirmResp.Body.String())
	}
}

func TestAdminSettingsValidationAndLogFilter(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "s.db"), bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gw := gate.New(db, provider.New(time.Second), nil)
	if err := gw.LoadConfiguration(t.Context()); err != nil {
		t.Fatal(err)
	}
	server := &Server{Store: db, Gateway: gw, Provider: gw.Provider}

	// Bad field type must fail atomically without persisting valid sibling fields.
	badType := httptest.NewRecorder()
	server.adminRoute(badType, httptest.NewRequest(http.MethodPatch, "/admin/api/settings", strings.NewReader(`{"global_concurrency":64,"refresh_interval_seconds":"bad"}`)))
	if badType.Code != 400 || !strings.Contains(badType.Body.String(), "设置字段格式无效") {
		t.Fatalf("bad type status=%d body=%s", badType.Code, badType.Body.String())
	}
	if gw.Settings().GlobalConcurrency != store.DefaultSettings().GlobalConcurrency {
		t.Fatalf("partial mutation leaked: %+v", gw.Settings())
	}

	// Semantic validation error must surface the exact Chinese reason.
	badRange := httptest.NewRecorder()
	server.adminRoute(badRange, httptest.NewRequest(http.MethodPatch, "/admin/api/settings", strings.NewReader(`{"refresh_interval_seconds":5}`)))
	if badRange.Code != 400 || !strings.Contains(badRange.Body.String(), "自动刷新周期") {
		t.Fatalf("bad range status=%d body=%s", badRange.Code, badRange.Body.String())
	}

	// logFilter accepts both account_id and legacy account query parameter.
	f1 := logFilter(httptest.NewRequest(http.MethodGet, "/admin/api/logs?account_id=cn:a1", nil))
	f2 := logFilter(httptest.NewRequest(http.MethodGet, "/admin/api/logs?account=cn:a2", nil))
	if f1.AccountID != "cn:a1" || f2.AccountID != "cn:a2" {
		t.Fatalf("unexpected logFilter account ids: %q / %q", f1.AccountID, f2.AccountID)
	}
}

func TestAdminDashboardPartialQuotaCoverageAndRecentFailedLogs(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "dash.db"), bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()

	// A 有额度，B 未同步额度，C 额度为 0（SaveQuota 应自动置 Exhausted）
	for _, id := range []string{"cn:a", "cn:b", "cn:c"} {
		if err := db.SaveAccount(credential.Credential{ID: id, Region: "cn", UID: id, AccessToken: "tok-" + id, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	q120, q0 := 120.0, 0.0
	if err := db.SaveQuota(ctx, store.AccountState{AccountID: "cn:a", Plan: "free", QuotaRemaining: &q120, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveQuota(ctx, store.AccountState{AccountID: "cn:c", Plan: "free", QuotaRemaining: &q0, QuotaUnit: "credits"}); err != nil {
		t.Fatal(err)
	}

	dayStart := gate.StartOfCheckinDay(time.Now())
	ttft100, ttft300 := int64(100), int64(300)
	logs := make([]store.RequestLog, 0, 130)
	for i := range 120 {
		var ttft *int64
		if i == 0 {
			ttft = &ttft100
		} else if i == 1 {
			ttft = &ttft300
		}
		logs = append(logs, store.RequestLog{
			RequestID: fmt.Sprintf("ok-%d", i), AccountID: "cn:a", Model: "m1", Result: "success",
			StartedAt: dayStart.Add(time.Duration(i) * time.Millisecond), Status: 200, TTFTMS: ttft,
		})
	}
	for i := range 6 {
		status, result := 502, "upstream_error"
		if i == 5 {
			status, result = 200, "stream_error"
		}
		logs = append(logs, store.RequestLog{
			RequestID: fmt.Sprintf("err-%d", i), AccountID: "cn:a", Model: "m1", Result: result,
			StartedAt: dayStart.Add(time.Duration(200+i) * time.Millisecond), Status: status,
		})
	}
	if err := db.InsertRequestLogs(ctx, logs); err != nil {
		t.Fatal(err)
	}

	gw := gate.New(db, provider.New(time.Second), nil)
	server := &Server{Store: db, Gateway: gw, Provider: gw.Provider}
	rec := httptest.NewRecorder()
	server.adminRoute(rec, httptest.NewRequest(http.MethodGet, "/admin/api/dashboard", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		AccountsAvailable    int                `json:"accounts_available"`
		AccountsTotal        int                `json:"accounts_total"`
		QuotaCoveredAccounts int                `json:"quota_covered_accounts"`
		QuotaRemaining       *float64           `json:"quota_remaining"`
		QuotaUnit            string             `json:"quota_unit"`
		AverageTTFTMS        *float64           `json:"average_ttft_ms"`
		Errors               []store.RequestLog `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.AccountsTotal != 3 || body.AccountsAvailable != 2 || body.QuotaCoveredAccounts != 1 {
		t.Fatalf("unexpected account/quota counts: %+v", body)
	}
	if body.QuotaRemaining == nil || *body.QuotaRemaining != 120 || body.QuotaUnit != "credits" {
		t.Fatalf("partial quota should still aggregate: %+v", body)
	}
	if body.AverageTTFTMS == nil || *body.AverageTTFTMS != 200 {
		t.Fatalf("expected average_ttft_ms=200, got %+v", body.AverageTTFTMS)
	}
	if len(body.Errors) != 5 || body.Errors[0].RequestID != "err-5" || body.Errors[4].RequestID != "err-1" {
		t.Fatalf("unexpected recent failed logs: %#v", body.Errors)
	}
}

func TestAdminErrorResponsesAndProxyInUseStatus(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "admin_err.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gw := gate.New(db, provider.New(time.Second), nil)
	server := &Server{Store: db, Gateway: gw, Provider: gw.Provider}

	// 1. decodeJSON 失败必须返回 400 JSON 错误而非 200 空体
	badReq := httptest.NewRequest(http.MethodPost, "/admin/api/keys", strings.NewReader(`{"unknown":1}`))
	badRec := httptest.NewRecorder()
	server.adminRoute(badRec, badReq)
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), `"invalid_request"`) {
		t.Fatalf("expected 400 invalid_request, got status=%d body=%s", badRec.Code, badRec.Body.String())
	}

	// 2. PATCH /admin/api/settings 遇到未知字段应返回 400
	unknownSettingReq := httptest.NewRequest(http.MethodPatch, "/admin/api/settings", strings.NewReader(`{"nonexistent_flag":true}`))
	unknownSettingRec := httptest.NewRecorder()
	server.adminRoute(unknownSettingRec, unknownSettingReq)
	if unknownSettingRec.Code != http.StatusBadRequest || !strings.Contains(unknownSettingRec.Body.String(), `"invalid_settings"`) {
		t.Fatalf("expected 400 invalid_settings, got status=%d body=%s", unknownSettingRec.Code, unknownSettingRec.Body.String())
	}

	// 3. 删除正在被全局设置使用的代理应返回 409 proxy_in_use
	name, addr := "node-1", "socks5h://127.0.0.1:1080"
	px, err := db.SaveProxy(t.Context(), "", &name, &addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gw.ChangeSettings(t.Context(), func(s *store.Settings) { s.GlobalProxyID = px.ID }); err != nil {
		t.Fatal(err)
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/api/proxies/"+px.ID, nil)
	delRec := httptest.NewRecorder()
	server.adminRoute(delRec, delReq)
	if delRec.Code != http.StatusConflict || !strings.Contains(delRec.Body.String(), `"proxy_in_use"`) {
		t.Fatalf("expected 409 proxy_in_use, got status=%d body=%s", delRec.Code, delRec.Body.String())
	}

	// 4. 非 GET 请求 dashboard/logs 应返回 405
	postDash := httptest.NewRecorder()
	server.adminRoute(postDash, httptest.NewRequest(http.MethodPost, "/admin/api/dashboard", nil))
	if postDash.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /admin/api/dashboard status=%d, want 405", postDash.Code)
	}
}
