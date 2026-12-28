package gate

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func checkinAt(hour, minute int) time.Time {
	return time.Date(2026, 12, 28, hour, minute, 0, 0, beijingZone)
}

func setupCheckinGateway(t *testing.T, handler http.HandlerFunc) (*Gateway, *store.Store, *httptest.Server) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "gate.db"), []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client := provider.New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	client.Bases["intl"] = server.URL
	gw := New(db, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := gw.LoadConfiguration(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw.randOffsetFn = func(window time.Duration) (time.Duration, error) { return window / 2, nil }
	return gw, db, server
}

func TestPlanACheckinWindowRetryAndMissedPolicy(t *testing.T) {
	var claimCalls atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)

	gw, db, _ := setupCheckinGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false,"streak_days":3}}`)
		case "/v2/billing/meter/daily-checkin":
			n := claimCalls.Add(1)
			if shouldFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"code":10001,"msg":"签到失败，请稍后重试"}`)
				return
			}
			fmt.Fprintf(w, `{"code":0,"data":{"credit":100,"streak_days":%d}}`, 3+int(n))
		case "/billing/meter/get-user-resource-summary":
			fmt.Fprint(w, `{"code":0,"data":{"SubscriptionPackageName":"体验版","Packages":[{"CycleRemainCapacity":"200","CycleTotalCapacity":"300","CapacityUnit":"credits"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	personal := credential.Credential{ID: "cn:personal", Region: "cn", UID: "personal", AccessToken: "tok", Enabled: true}
	enterprise := credential.Credential{ID: "cn:ent", Region: "cn", UID: "ent", EnterpriseID: "ent-1", AccessToken: "tok2", Enabled: true}
	if err := db.SaveAccount(personal); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAccount(enterprise); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAccountHealth(context.Background(), personal.ID, "Exhausted", "upstream_quota_exhausted", time.Time{}); err != nil {
		t.Fatal(err)
	}

	now := checkinAt(7, 30)
	gw.nowFn = func() time.Time { return now }

	// 07:30 仅生成随机计划（FirstAt=08:45, RetryAt=09:45），不发请求
	gw.tickCheckin(context.Background())
	if claimCalls.Load() != 0 {
		t.Fatalf("expected 0 claims before window, got %d", claimCalls.Load())
	}

	// 08:44 仍不触发
	now = checkinAt(8, 44)
	gw.tickCheckin(context.Background())
	if claimCalls.Load() != 0 {
		t.Fatalf("expected 0 claims before random slot, got %d", claimCalls.Load())
	}

	// 08:45 触发首次尝试（失败），记录 attempts=1 status=failed
	now = checkinAt(8, 45)
	gw.tickCheckin(context.Background())
	if claimCalls.Load() != 1 {
		t.Fatalf("expected 1 claim at 08:45, got %d", claimCalls.Load())
	}
	rec, _ := db.GetAccountCheckin(context.Background(), personal.ID)
	if rec.Status != "failed" || rec.Attempts != 1 || rec.RetryEnd {
		t.Fatalf("unexpected record after first failure: %+v", rec)
	}

	// 09:45 前不会提前重试；09:45 次窗口重试成功，同步余额并解除 Exhausted
	now = checkinAt(9, 44)
	gw.tickCheckin(context.Background())
	if claimCalls.Load() != 1 {
		t.Fatalf("retried too early: %d", claimCalls.Load())
	}
	shouldFail.Store(false)
	now = checkinAt(9, 45)
	gw.tickCheckin(context.Background())
	if claimCalls.Load() != 2 {
		t.Fatalf("expected retry at 09:45, got %d", claimCalls.Load())
	}
	rec, _ = db.GetAccountCheckin(context.Background(), personal.ID)
	if rec.Status != "checked" || rec.LastSuccessDay != "2026-12-28" || rec.Credit == nil || *rec.Credit != 100 {
		t.Fatalf("unexpected checked record: %+v", rec)
	}
	states, _ := db.AccountStates(context.Background())
	if states[personal.ID].Status != "Active" {
		t.Fatalf("account status = %q, want Active after quota recovery", states[personal.ID].Status)
	}
	// 企业号不参与签到
	entRec, _ := db.GetAccountCheckin(context.Background(), enterprise.ID)
	if entRec.Attempts != 0 || entRec.PlanDay != "" {
		t.Fatalf("enterprise account unexpectedly scheduled: %+v", entRec)
	}

	// 晚些时候才添加的新账号若已错过随机时间点，标 missed 且不自动补签
	late := credential.Credential{ID: "intl:late", Region: "intl", UID: "late", AccessToken: "tok3", Enabled: true}
	if err := db.SaveAccount(late); err != nil {
		t.Fatal(err)
	}
	now = checkinAt(9, 0)
	gw.tickCheckin(context.Background())
	lateRec, _ := db.GetAccountCheckin(context.Background(), late.ID)
	if lateRec.Status != "missed" || claimCalls.Load() != 2 {
		t.Fatalf("late account should be missed without auto-catchup: rec=%+v calls=%d", lateRec, claimCalls.Load())
	}

	// 手动点击仍可补签，且当天重复点击不重复打上游
	res, err := gw.CheckinAccount(context.Background(), late.ID)
	if err != nil || res.Outcome != provider.CheckinOutcomeChecked || claimCalls.Load() != 3 {
		t.Fatalf("manual checkin failed: res=%+v err=%v calls=%d", res, err, claimCalls.Load())
	}
	res2, err2 := gw.CheckinAccount(context.Background(), late.ID)
	if err2 != nil || res2.Outcome != provider.CheckinOutcomeAlready || claimCalls.Load() != 3 {
		t.Fatalf("duplicate manual checkin should short-circuit: res=%+v err=%v calls=%d", res2, err2, claimCalls.Load())
	}
}

func TestWelfareRefreshesTokenOn401AndDisabledAccountRejected(t *testing.T) {
	var refreshed atomic.Int32
	var compCalls atomic.Int32
	gw, db, _ := setupCheckinGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/token/refresh":
			refreshed.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"accessToken":"new-tok","refreshToken":"new-ref","expiresIn":3600}}`)
		case "/billing/meter/compensation-status":
			compCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer new-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"code":401,"msg":"unauthorized"}`)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"active":false,"claimed":true}}`)
		default:
			fmt.Fprint(w, `{"code":0,"data":{}}`)
		}
	})

	acc := credential.Credential{ID: "cn:refresh-welfare", Region: "cn", UID: "u1", AccessToken: "old-tok", RefreshToken: "old-ref", Enabled: true}
	if err := db.SaveAccount(acc); err != nil {
		t.Fatal(err)
	}
	res, err := gw.RunWelfareAccount(context.Background(), acc.ID)
	if err != nil || res.Outcome != "welfare" {
		t.Fatalf("RunWelfareAccount after 401 refresh failed: res=%+v err=%v", res, err)
	}
	if refreshed.Load() != 1 || compCalls.Load() != 2 {
		t.Fatalf("expected 1 refresh and 2 compensation checks, got refresh=%d comp=%d", refreshed.Load(), compCalls.Load())
	}

	disabled := credential.Credential{ID: "cn:disabled-acc", Region: "cn", UID: "u2", AccessToken: "tok", Enabled: false}
	if err := db.SaveAccount(disabled); err != nil {
		t.Fatal(err)
	}
	if res, err := gw.CheckinAccount(context.Background(), disabled.ID); err == nil || res.Outcome != "disabled" {
		t.Fatalf("disabled account checkin should fail with disabled outcome, got res=%+v err=%v", res, err)
	}
}
