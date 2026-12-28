package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
)

func TestQuotaNormalizesCreditAndCreditsAndExtractsExpiry(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/get-user-resource-summary":
			fmt.Fprint(w, `{"code":0,"data":{"SubscriptionPackageName":"Free","Packages":[{"PackageCode":"bonus","CycleRemainCapacity":"250","CycleTotalCapacity":"250","CapacityUnit":"credit"},{"PackageCode":"free","CycleRemainCapacity":"99.83","CycleTotalCapacity":"100","CapacityUnit":"credits"}]}}`)
		case "/v2/billing/meter/get-user-resource":
			fmt.Fprint(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacityRemainPrecise":"250","CycleEndTime":"2027-01-10 22:49:22"},{"CycleCapacityRemainPrecise":"25","CycleEndTime":"2026-12-31 23:59:59"}]}}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["intl"] = server.URL
	q, err := client.QuotaWithExpiry(context.Background(), credential.Credential{Region: "intl", UID: "u1", AccessToken: "tok"})
	if err != nil {
		t.Fatalf("Quota failed: %v", err)
	}
	if q.Plan != "Free" || q.Unit != "credits" || q.Remaining == nil || *q.Remaining != 349.83 || q.Total == nil || *q.Total != 350 {
		t.Fatalf("unexpected quota: %#v", q)
	}
	wantReset, _ := time.ParseInLocation("2006-01-02 15:04:05", "2026-12-31 23:59:59", beijingZone)
	if q.ResetAt != wantReset.Unix() {
		t.Fatalf("ResetAt = %d, want %d", q.ResetAt, wantReset.Unix())
	}
}

func TestDailyCheckinSuccessAndIdempotencyAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		statusBody   string
		claimStatus  int
		claimBody    string
		wantOutcome  string
		wantCredit   float64
		wantErr      bool
		wantClaimReq int32
	}{
		{
			name:         "cn_claim_success",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false,"streak_days":1,"end_time":"2026-12-31 23:59:59"}}`,
			claimStatus:  200,
			claimBody:    `{"code":0,"data":{"credit":100,"streak_days":2,"cumulative_days":2}}`,
			wantOutcome:  CheckinOutcomeChecked,
			wantCredit:   100,
			wantClaimReq: 1,
		},
		{
			name:         "already_short_circuit_status",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":true,"streak_days":5}}`,
			wantOutcome:  CheckinOutcomeAlready,
			wantClaimReq: 0,
		},
		{
			name:         "inactive_short_circuit_status",
			statusBody:   `{"code":0,"data":{"active":false,"today_checked_in":false}}`,
			wantOutcome:  CheckinOutcomeInactive,
			wantClaimReq: 0,
		},
		{
			name:         "already_400_code_10001",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false}}`,
			claimStatus:  400,
			claimBody:    `{"code":10001,"msg":"今天已签到，请明天再来"}`,
			wantOutcome:  CheckinOutcomeAlready,
			wantClaimReq: 1,
		},
		{
			name:         "already_200_code_0_msg",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false}}`,
			claimStatus:  200,
			claimBody:    `{"code":0,"msg":"今天已签到，请明天再来"}`,
			wantOutcome:  CheckinOutcomeAlready,
			wantClaimReq: 1,
		},
		{
			name:         "already_200_null",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false}}`,
			claimStatus:  200,
			claimBody:    `null`,
			wantOutcome:  CheckinOutcomeAlready,
			wantClaimReq: 1,
		},
		{
			name:         "transient_10001_retry_later",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false}}`,
			claimStatus:  200,
			claimBody:    `{"code":10001,"msg":"签到失败，请稍后重试"}`,
			wantOutcome:  CheckinOutcomeRetryable,
			wantErr:      true,
			wantClaimReq: 1,
		},
		{
			name:         "pending_429_10001",
			statusBody:   `{"code":0,"data":{"active":true,"today_checked_in":false}}`,
			claimStatus:  429,
			claimBody:    `{"code":10001,"msg":"请求处理中，请勿重复操作"}`,
			wantOutcome:  CheckinOutcomePending,
			wantErr:      true,
			wantClaimReq: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var claims atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/billing/meter/checkin-activity-status":
					w.WriteHeader(200)
					_, _ = w.Write([]byte(tc.statusBody))
				case "/v2/billing/meter/daily-checkin":
					claims.Add(1)
					w.WriteHeader(tc.claimStatus)
					_, _ = w.Write([]byte(tc.claimBody))
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()

			client := New(time.Second)
			client.HTTP = server.Client()
			client.Bases["cn"] = server.URL
			out, err := client.DailyCheckin(context.Background(), credential.Credential{Region: "cn", UID: "u1", AccessToken: "tok"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%t (out=%#v)", err, tc.wantErr, out)
			}
			if out.Outcome != tc.wantOutcome {
				t.Fatalf("outcome=%q want=%q", out.Outcome, tc.wantOutcome)
			}
			if tc.wantCredit > 0 && (out.Credit == nil || *out.Credit != tc.wantCredit) {
				t.Fatalf("credit=%v want=%v", out.Credit, tc.wantCredit)
			}
			if claims.Load() != tc.wantClaimReq {
				t.Fatalf("claim requests=%d want=%d", claims.Load(), tc.wantClaimReq)
			}
		})
	}
}

func TestDailyCheckinRejectsEnterprise(t *testing.T) {
	client := New(time.Second)
	_, err := client.DailyCheckin(context.Background(), credential.Credential{Region: "cn", UID: "u1", EnterpriseID: "ent-1", AccessToken: "tok"})
	if !errors.Is(err, ErrCheckinUnsupported) {
		t.Fatalf("expected ErrCheckinUnsupported, got %v", err)
	}
}

func TestRunPersonalWelfareClaimsCompensationTasksTravelAndLottery(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/compensation-status":
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"claimed":false,"credit_num":100}}`)
		case "/billing/meter/claim-compensation":
			fmt.Fprint(w, `{"code":0,"data":{"credit":100}}`)
		case "/v2/activity/growth/tasks":
			fmt.Fprint(w, `{"code":0,"data":{"tasks":[{"task_code":"t1","title":"测试任务","accept_status":"accepted","has_reward":true,"reward_credit":50,"progress":{"current":1,"target":1}},{"task_code":"t2","title":"已完成任务","accept_status":"completed","claimed_button_text":"已完成","has_reward":true,"reward_credit":300,"progress":{"current":1,"target":1}}]}}`)
		case "/activity/growth/tasks/t1/claim":
			fmt.Fprint(w, `{"code":0,"data":{"already_claimed":false,"credit":50}}`)
		case "/activity/growth/streak":
			fmt.Fprint(w, `{"code":0,"data":{"streak":{"days":7},"redemption_status":{"tier_7d_status":"claimable","tiers":[{"tier":"7d","credit":20}]}}}`)
		case "/activity/growth/redeem":
			fmt.Fprint(w, `{"code":0,"data":{"credit_granted":20}}`)
		case "/activity/growth/buddy/info":
			fmt.Fprint(w, `{"code":0,"data":{"buddy":{"id":1}}}`)
		case "/activity/growth/buddy/travel/status":
			fmt.Fprint(w, `{"code":0,"data":{"state":"arrived","record_id":88,"daily_limit_reached":false,"reward_credit":30}}`)
		case "/activity/growth/buddy/travel/claim":
			fmt.Fprint(w, `{"code":0,"data":{"reward_credit":30}}`)
		case "/activity/growth/buddy/travel/depart":
			fmt.Fprint(w, `{"code":0,"data":{}}`)
		case "/activity/growth/lottery/summary":
			fmt.Fprint(w, `{"code":0,"data":{"chances":1}}`)
		case "/activity/growth/lottery/draw":
			fmt.Fprint(w, `{"code":0,"data":{"credit":15,"prize_name":"15积分"}}`)
		case "/v2/report":
			fmt.Fprint(w, `{"code":0,"data":{}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	client := New(time.Second)
	client.HTTP = server.Client()
	client.Bases["cn"] = server.URL
	report, err := client.RunPersonalWelfare(context.Background(), credential.Credential{Region: "cn", UID: "u1", AccessToken: "tok"}, true)
	if err != nil {
		t.Fatalf("RunPersonalWelfare failed: %v", err)
	}
	if report.ClaimedCredits != 215 || report.StreakDays != 7 || len(report.Actions) != 7 {
		t.Fatalf("unexpected welfare report: %+v", report)
	}
	joined := strings.Join(report.Actions, ",")
	if !strings.Contains(joined, "补偿") || !strings.Contains(joined, "猫猫旅行") || !strings.Contains(joined, "抽奖") {
		t.Fatalf("missing expected actions: %v", report.Actions)
	}
}
