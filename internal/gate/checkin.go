package gate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

var beijingZone = time.FixedZone("UTC+8", 8*3600)

var ErrCheckinBusy = errors.New("account check-in is already running")

type CheckinActionResult struct {
	Outcome        string   `json:"outcome"`
	Day            string   `json:"day"`
	Credit         *float64 `json:"credit,omitempty"`
	StreakDays     int      `json:"streak_days,omitempty"`
	WelfareCredits int64    `json:"welfare_credits,omitempty"`
	Message        string   `json:"message"`
}

func randomCheckinOffset(window time.Duration) (time.Duration, error) {
	secs := int64(window / time.Second)
	if secs <= 1 {
		return 0, nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(secs))
	if err != nil {
		return 0, err
	}
	return time.Duration(n.Int64()) * time.Second, nil
}

func CheckinDay(now time.Time) string {
	return now.In(beijingZone).Format("2006-01-02")
}

// StartOfCheckinDay 返回与每日签到一致的北京时间（UTC+8）当日零点时刻，供仪表盘统计统一口径。
func StartOfCheckinDay(now time.Time) time.Time {
	n := now.In(beijingZone)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, beijingZone)
}

func checkinWindows(now time.Time, settings store.Settings) (time.Time, time.Time, time.Time) {
	n := now.In(beijingZone)
	startMin, err1 := store.ParseClockMinute(settings.CheckinWindowStart)
	endMin, err2 := store.ParseClockMinute(settings.CheckinWindowEnd)
	retryMin, err3 := store.ParseClockMinute(settings.CheckinRetryEnd)
	if err1 != nil || err2 != nil || err3 != nil || startMin >= endMin || endMin > retryMin {
		startMin, endMin, retryMin = 8*60, 9*60+30, 10*60
	}
	dayStart := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, beijingZone)
	return dayStart.Add(time.Duration(startMin) * time.Minute),
		dayStart.Add(time.Duration(endMin) * time.Minute),
		dayStart.Add(time.Duration(retryMin) * time.Minute)
}

func (g *Gateway) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

func (g *Gateway) tryStartCheckin(id string) bool {
	g.checkinMu.Lock()
	defer g.checkinMu.Unlock()
	if g.checkinActive[id] {
		return false
	}
	g.checkinActive[id] = true
	return true
}

func (g *Gateway) finishCheckin(id string) {
	g.checkinMu.Lock()
	delete(g.checkinActive, id)
	g.checkinMu.Unlock()
}

func (g *Gateway) CheckinAccount(ctx context.Context, id string) (CheckinActionResult, error) {
	return g.checkinAccount(ctx, id, g.Settings().AutoWelfareEnabled)
}

func (g *Gateway) RunWelfareAccount(ctx context.Context, id string) (CheckinActionResult, error) {
	account, err := g.Store.GetAccount(id)
	if err != nil {
		return CheckinActionResult{}, err
	}
	today := CheckinDay(g.now())
	if !account.Enabled {
		return CheckinActionResult{Outcome: "disabled", Day: today, Message: "账号已停用"}, errNoAccount
	}
	if strings.TrimSpace(account.EnterpriseID) != "" || account.Region != "cn" {
		return CheckinActionResult{Outcome: "unsupported", Day: today, Message: "仅国内区个人账号支持成长福利维护"}, provider.ErrCheckinUnsupported
	}
	if !g.tryStartCheckin(id) {
		return CheckinActionResult{}, ErrCheckinBusy
	}
	defer g.finishCheckin(id)
	account, report, err := g.executeWelfareWithRefresh(ctx, account)
	if err != nil {
		g.observeFailure(ctx, account, err)
		return CheckinActionResult{}, err
	}
	rec, _ := g.Store.GetAccountCheckin(ctx, id)
	rec.AccountID = id
	rec.WelfareDay = today
	if report.StreakDays > 0 {
		rec.StreakDays = report.StreakDays
	}
	if len(report.Actions) > 0 {
		rec.Message = strings.Join(report.Actions, "；")
	} else {
		rec.Message = "已完成福利巡检，暂无新增可领奖励"
	}
	_ = g.Store.SaveAccountCheckin(ctx, rec)
	if report.ClaimedCredits > 0 {
		_ = g.refreshQuotaForAccount(ctx, account)
	}
	return CheckinActionResult{
		Outcome:        "welfare",
		Day:            today,
		StreakDays:     report.StreakDays,
		WelfareCredits: report.ClaimedCredits,
		Message:        rec.Message,
	}, nil
}

func (g *Gateway) checkinAccount(ctx context.Context, id string, withWelfare bool) (CheckinActionResult, error) {
	account, err := g.Store.GetAccount(id)
	if err != nil {
		return CheckinActionResult{}, err
	}
	today := CheckinDay(g.now())
	if !account.Enabled {
		return CheckinActionResult{Outcome: "disabled", Day: today, Message: "账号已停用"}, errNoAccount
	}
	if strings.TrimSpace(account.EnterpriseID) != "" {
		return CheckinActionResult{Outcome: "unsupported", Day: today, Message: "企业账号不支持个人每日签到"}, provider.ErrCheckinUnsupported
	}
	if !g.tryStartCheckin(id) {
		return CheckinActionResult{}, ErrCheckinBusy
	}
	defer g.finishCheckin(id)

	states, err := g.Store.AccountStates(ctx)
	if err == nil {
		st := states[id]
		now := g.now()
		if st.ReadyAt > now.Unix() {
			return CheckinActionResult{}, coolingError(time.Unix(st.ReadyAt, 0), now)
		}
	}

	rec, _ := g.Store.GetAccountCheckin(ctx, id)
	rec.AccountID = id
	now := g.now()
	if rec.LastSuccessDay == today && (rec.Status == "checked" || rec.Status == "already") {
		res := CheckinActionResult{
			Outcome:    provider.CheckinOutcomeAlready,
			Day:        today,
			Credit:     rec.Credit,
			StreakDays: rec.StreakDays,
			Message:    rec.Message,
		}
		if res.Message == "" {
			res.Message = "今日已签到"
		}
		if withWelfare && account.Region == "cn" && rec.WelfareDay != today {
			if freshAcc, report, werr := g.executeWelfareWithRefresh(ctx, account); werr == nil {
				account = freshAcc
				rec.WelfareDay = today
				res.WelfareCredits = report.ClaimedCredits
				if len(report.Actions) > 0 {
					rec.Message += "（" + strings.Join(report.Actions, "，") + "）"
					res.Message = rec.Message
				}
				_ = g.Store.SaveAccountCheckin(ctx, rec)
				if report.ClaimedCredits > 0 {
					_ = g.refreshQuotaForAccount(ctx, account)
				}
			}
		}
		return res, nil
	}

	freshAcc, outcome, err := g.executeCheckinWithRefresh(ctx, account)
	account = freshAcc
	rec, _ = g.Store.GetAccountCheckin(ctx, id)
	rec.AccountID = id
	now = g.now()
	if rec.PlanDay != today {
		rec.PlanDay = today
		rec.Attempts = 0
		rec.RetryEnd = false
	}
	rec.LastAt = now.UnixMilli()

	if err != nil {
		g.observeFailure(ctx, account, err)
		rec.Status = "failed"
		rec.Message = safeCheckinErrorText(outcome, err)
		_ = g.Store.SaveAccountCheckin(ctx, rec)
		return CheckinActionResult{Outcome: "failed", Day: today, Message: rec.Message}, err
	}

	res := applyCheckinOutcome(&rec, outcome, today)
	if withWelfare && account.Region == "cn" && rec.WelfareDay != today &&
		(outcome.Outcome == provider.CheckinOutcomeChecked || outcome.Outcome == provider.CheckinOutcomeAlready) {
		if updatedAcc, report, werr := g.executeWelfareWithRefresh(ctx, account); werr == nil {
			account = updatedAcc
			rec.WelfareDay = today
			res.WelfareCredits = report.ClaimedCredits
			if len(report.Actions) > 0 {
				rec.Message += "（" + strings.Join(report.Actions, "，") + "）"
				res.Message = rec.Message
			}
		}
	}
	if saveErr := g.Store.SaveAccountCheckin(ctx, rec); saveErr != nil {
		return res, saveErr
	}
	if outcome.Outcome == provider.CheckinOutcomeChecked || outcome.Outcome == provider.CheckinOutcomeAlready || res.WelfareCredits > 0 {
		_ = g.refreshQuotaForAccount(ctx, account)
	}
	return res, nil
}

func (g *Gateway) executeCheckinWithRefresh(ctx context.Context, account credential.Credential) (credential.Credential, provider.CheckinOutcome, error) {
	fresh, err := g.freshAccount(ctx, account)
	if err != nil {
		return account, provider.CheckinOutcome{}, err
	}
	account = fresh
	outcome, err := g.Provider.DailyCheckin(g.accountContext(ctx, account), account)
	if unauthorized(err) && account.RefreshToken != "" {
		if refreshed, rerr := g.refresh(ctx, account); rerr == nil {
			account = refreshed
			outcome, err = g.Provider.DailyCheckin(g.accountContext(ctx, account), account)
		}
	}
	return account, outcome, err
}

func (g *Gateway) executeWelfareWithRefresh(ctx context.Context, account credential.Credential) (credential.Credential, provider.WelfareReport, error) {
	fresh, err := g.freshAccount(ctx, account)
	if err != nil {
		return account, provider.WelfareReport{}, err
	}
	account = fresh
	report, err := g.Provider.RunPersonalWelfare(g.accountContext(ctx, account), account, true)
	if unauthorized(err) && account.RefreshToken != "" {
		if refreshed, rerr := g.refresh(ctx, account); rerr == nil {
			account = refreshed
			report, err = g.Provider.RunPersonalWelfare(g.accountContext(ctx, account), account, true)
		}
	}
	return account, report, err
}

func applyCheckinOutcome(rec *store.AccountCheckin, out provider.CheckinOutcome, today string) CheckinActionResult {
	res := CheckinActionResult{
		Outcome:    out.Outcome,
		Day:        today,
		Credit:     out.Credit,
		StreakDays: out.StreakDays,
	}
	if out.StreakDays > 0 {
		rec.StreakDays = out.StreakDays
	}
	switch out.Outcome {
	case provider.CheckinOutcomeChecked:
		rec.Status = "checked"
		rec.LastSuccessDay = today
		rec.Credit = out.Credit
		if out.Credit != nil {
			rec.Message = fmt.Sprintf("今日签到 +%g 积分", *out.Credit)
		} else if out.CreditDelayed {
			rec.Message = "今日签到成功，积分稍后入账"
		} else {
			rec.Message = "今日签到成功"
		}
	case provider.CheckinOutcomeAlready:
		rec.Status = "already"
		rec.LastSuccessDay = today
		rec.Message = "今日已签到"
	case provider.CheckinOutcomeInactive:
		rec.Status = "inactive"
		rec.Message = "签到活动未开启"
	default:
		rec.Status = out.Outcome
		rec.Message = out.Message
	}
	if rec.StreakDays > 0 {
		rec.Message += fmt.Sprintf("（连签 %d 天）", rec.StreakDays)
	}
	res.Message = rec.Message
	return res
}

func safeCheckinErrorText(out provider.CheckinOutcome, err error) string {
	if out.Outcome == provider.CheckinOutcomePending {
		return "上游正在处理该笔签到，等待次窗口复核"
	}
	if out.Outcome == provider.CheckinOutcomeRetryable {
		return "签到遇到瞬时错误，将在重试窗口再试一次"
	}
	var upstream *provider.UpstreamError
	if errors.As(err, &upstream) {
		if upstream.StatusCode == http.StatusUnauthorized || (upstream.StatusCode == http.StatusForbidden && upstream.Code == 11140) {
			return "凭据已失效或账号受限，请重新授权"
		}
		if upstream.StatusCode != 0 {
			return fmt.Sprintf("签到失败（HTTP %d，业务码 %d）", upstream.StatusCode, upstream.Code)
		}
		return fmt.Sprintf("签到失败（业务码 %d）", upstream.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "签到请求超时"
	}
	if errors.Is(err, context.Canceled) {
		return "签到请求已取消"
	}
	return "签到请求失败"
}

type scheduledCheckinJob struct {
	account credential.Credential
	day     string
	attempt int
	until   time.Time
}

// tickCheckin 按方案 A 在北京时间固定窗口内规划随机时点并仅对到达时点的账号触发一次签到。
func (g *Gateway) tickCheckin(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := g.now()
	jobs := g.planAndClaimCheckins(ctx, now)
	if len(jobs) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func(j scheduledCheckinJob) {
			defer wg.Done()
			g.runScheduledCheckinJob(ctx, j)
		}(job)
	}
	wg.Wait()
}

func (g *Gateway) planAndClaimCheckins(ctx context.Context, now time.Time) []scheduledCheckinJob {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return nil
	}
	checkins, err := g.Store.AccountCheckins(ctx)
	if err != nil {
		return nil
	}
	settings := g.Settings()
	today := CheckinDay(now)
	start, retryStart, retryEnd := checkinWindows(now, settings)
	randFn := g.randOffsetFn
	if randFn == nil {
		randFn = randomCheckinOffset
	}

	var jobs []scheduledCheckinJob
	for _, acc := range accounts {
		if strings.TrimSpace(acc.EnterpriseID) != "" {
			continue
		}
		status := EffectiveStatus(acc, states[acc.ID], now)
		if !acc.Enabled || status == "Invalid" || status == "Disabled" || (status == "Expired" && acc.RefreshToken == "") {
			continue
		}
		if states[acc.ID].ReadyAt > now.Unix() {
			continue
		}
		rec := checkins[acc.ID]
		rec.AccountID = acc.ID
		dirty := false

		if rec.PlanDay != today {
			firstOff, e1 := randFn(retryStart.Sub(start))
			retryOff, e2 := randFn(retryEnd.Sub(retryStart))
			if e1 != nil || e2 != nil {
				continue
			}
			rec.PlanDay = today
			rec.Attempts = 0
			rec.RetryEnd = false
			rec.FirstAt = start.Add(firstOff).UnixMilli()
			rec.RetryAt = retryStart.Add(retryOff).UnixMilli()
			rec.Credit = nil
			if rec.LastSuccessDay == today {
				rec.Status = "already"
				rec.Message = "今日已签到"
			} else if rec.FirstAt <= now.UnixMilli() && !now.Before(start) {
				// 方案 A：若当天创建计划时已错过随机时间点，标为 missed，不突击补签
				rec.Status = "missed"
				rec.Message = "今日随机签到时点已过；可手动签到或等待明日计划"
			} else {
				rec.Status = "pending"
				rec.Message = "等待北京时间窗口随机签到"
			}
			dirty = true
		}

		if rec.Status == "pending" && rec.Attempts == 0 && !now.Before(retryStart) {
			rec.Status = "missed"
			rec.Message = "今日主窗口已过；可手动签到或等待明日计划"
			dirty = true
		}
		if rec.Status == "failed" && rec.Attempts == 1 && !rec.RetryEnd && !now.Before(retryEnd) {
			rec.RetryEnd = true
			rec.Message = "今日重试窗口已过；不再自动重试"
			dirty = true
		}

		if dirty {
			if err := g.Store.SaveAccountCheckin(ctx, rec); err != nil {
				continue
			}
		}

		attempt := 0
		until := retryStart
		if rec.Status == "pending" && rec.Attempts == 0 && !now.Before(start) && now.Before(retryStart) && now.UnixMilli() >= rec.FirstAt {
			attempt = 1
			until = retryStart
		} else if rec.Status == "failed" && rec.Attempts == 1 && !rec.RetryEnd && !now.Before(retryStart) && now.Before(retryEnd) && now.UnixMilli() >= rec.RetryAt {
			attempt = 2
			until = retryEnd
		}
		if attempt == 0 {
			continue
		}
		claimed, cerr := g.Store.ClaimCheckinSlot(ctx, acc.ID, today, attempt, now.UnixMilli())
		if cerr != nil || !claimed {
			continue
		}
		jobs = append(jobs, scheduledCheckinJob{account: acc, day: today, attempt: attempt, until: until})
	}
	return jobs
}

func (g *Gateway) runScheduledCheckinJob(ctx context.Context, job scheduledCheckinJob) {
	if !g.tryStartCheckin(job.account.ID) {
		rec, _ := g.Store.GetAccountCheckin(ctx, job.account.ID)
		if rec.Status == "running" {
			rec.Status = "failed"
			rec.Message = "签到请求冲突，等待后续窗口或手动执行"
			_ = g.Store.SaveAccountCheckin(ctx, rec)
		}
		return
	}
	defer g.finishCheckin(job.account.ID)

	budget := job.until.Sub(g.now())
	if budget <= 0 {
		budget = 30 * time.Second
	}
	jobCtx, cancel := context.WithTimeout(ctx, min(budget, g.controlTimeout()+15*time.Second))
	defer cancel()

	account, outcome, err := g.executeCheckinWithRefresh(jobCtx, job.account)
	rec, _ := g.Store.GetAccountCheckin(ctx, job.account.ID)
	rec.AccountID = job.account.ID
	rec.PlanDay = job.day
	rec.Attempts = job.attempt
	rec.LastAt = g.now().UnixMilli()

	if err != nil {
		g.observeFailure(jobCtx, account, err)
		rec.Status = "failed"
		rec.Message = safeCheckinErrorText(outcome, err)
		if job.attempt >= 2 || !g.now().Before(job.until) {
			rec.RetryEnd = true
		}
		_ = g.Store.SaveAccountCheckin(ctx, rec)
		g.Logger.Warn("scheduled_checkin_failed", "account_id", job.account.ID, "region", job.account.Region, "attempt", job.attempt)
		return
	}

	res := applyCheckinOutcome(&rec, outcome, job.day)
	if outcome.Outcome == provider.CheckinOutcomeInactive {
		rec.RetryEnd = true
	} else if g.Settings().AutoWelfareEnabled && account.Region == "cn" && rec.WelfareDay != job.day &&
		(outcome.Outcome == provider.CheckinOutcomeChecked || outcome.Outcome == provider.CheckinOutcomeAlready) {
		if updatedAcc, report, werr := g.executeWelfareWithRefresh(jobCtx, account); werr == nil {
			account = updatedAcc
			rec.WelfareDay = job.day
			res.WelfareCredits = report.ClaimedCredits
			if len(report.Actions) > 0 {
				rec.Message += "（" + strings.Join(report.Actions, "，") + "）"
			}
		}
	}
	_ = g.Store.SaveAccountCheckin(ctx, rec)
	if outcome.Outcome == provider.CheckinOutcomeChecked || outcome.Outcome == provider.CheckinOutcomeAlready || res.WelfareCredits > 0 {
		_ = g.refreshQuotaForAccount(jobCtx, account)
	}
	g.Logger.Info("scheduled_checkin_completed", "account_id", job.account.ID, "region", job.account.Region, "outcome", outcome.Outcome)
}

func (g *Gateway) refreshExpiringCredentials(ctx context.Context) {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return
	}
	now := g.now()
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		if !acc.Enabled || acc.RefreshToken == "" || acc.ExpiresAt <= 0 {
			continue
		}
		st := EffectiveStatus(acc, states[acc.ID], now)
		if st == "Invalid" || st == "Disabled" || states[acc.ID].ReadyAt > now.Unix() {
			continue
		}
		if acc.ExpiresAt-now.Unix() <= 600 {
			_, _ = g.refresh(ctx, acc)
		}
	}
}

func (g *Gateway) syncAllQuotas(ctx context.Context) {
	accounts, states, err := g.Store.AccountSnapshot(ctx)
	if err != nil {
		return
	}
	now := g.now()
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		st := EffectiveStatus(acc, states[acc.ID], now)
		if !acc.Enabled || st == "Invalid" || st == "Disabled" || states[acc.ID].ReadyAt > now.Unix() {
			continue
		}
		_ = g.refreshQuotaForAccount(ctx, acc)
	}
}

// EffectiveCheckinView 返回面向管理界面展示的当日签到视图。
func EffectiveCheckinView(account credential.Credential, rec store.AccountCheckin, now time.Time) store.AccountCheckin {
	today := CheckinDay(now)
	if strings.TrimSpace(account.EnterpriseID) != "" {
		return store.AccountCheckin{AccountID: account.ID, PlanDay: today, Status: "unsupported", Message: "企业账号不参与个人每日签到"}
	}
	if rec.PlanDay == today {
		return rec
	}
	view := store.AccountCheckin{AccountID: account.ID, PlanDay: today, StreakDays: rec.StreakDays}
	if rec.LastSuccessDay == today {
		view.Status = "already"
		view.LastSuccessDay = today
		view.Credit = rec.Credit
		view.LastAt = rec.LastAt
		view.Message = "今日已签到"
		return view
	}
	if !account.Enabled {
		view.Status = "disabled"
		view.Message = "账号已停用"
		return view
	}
	view.Status = "pending"
	view.Message = "今日尚未签到"
	return view
}
