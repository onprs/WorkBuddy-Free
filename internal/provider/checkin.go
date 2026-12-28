package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/onprs/workbuddy-free/internal/credential"
)

var ErrCheckinUnsupported = errors.New("enterprise accounts do not support personal daily check-in")

const (
	CheckinOutcomeChecked   = "checked"
	CheckinOutcomeAlready   = "already"
	CheckinOutcomeInactive  = "inactive"
	CheckinOutcomePending   = "pending"
	CheckinOutcomeRetryable = "retryable"
)

type CheckinStatus struct {
	Active         bool     `json:"active"`
	TodayCheckedIn bool     `json:"today_checked_in"`
	DailyCredit    *float64 `json:"daily_credit,omitempty"`
	TodayCredit    *float64 `json:"today_credit,omitempty"`
	TomorrowCredit *float64 `json:"tomorrow_credit,omitempty"`
	StreakDays     int      `json:"streak_days"`
	CumulativeDays int      `json:"cumulative_days"`
	TotalCredits   *float64 `json:"total_credits,omitempty"`
	ActivityName   string   `json:"activity_name,omitempty"`
	ThemeName      string   `json:"theme_name,omitempty"`
	StartTime      string   `json:"start_time,omitempty"`
	EndTime        string   `json:"end_time,omitempty"`
}

type CheckinOutcome struct {
	Outcome        string   `json:"outcome"`
	Credit         *float64 `json:"credit,omitempty"`
	CreditDelayed  bool     `json:"credit_delayed,omitempty"`
	StreakDays     int      `json:"streak_days"`
	CumulativeDays int      `json:"cumulative_days"`
	TotalCredits   *float64 `json:"total_credits,omitempty"`
	EndTime        string   `json:"end_time,omitempty"`
	Message        string   `json:"message,omitempty"`
}

func (c *Client) billingAccount(account credential.Credential) credential.Credential {
	if account.Domain == "" {
		if account.Region == "cn" {
			account.Domain = "www.codebuddy.cn"
		} else {
			account.Domain = "www.workbuddy.ai"
		}
	}
	return account
}

// CheckinStatus 只读探测当日签到活动状态与连签天数。
func (c *Client) CheckinStatus(ctx context.Context, account credential.Credential) (CheckinStatus, error) {
	if strings.TrimSpace(account.EnterpriseID) != "" {
		return CheckinStatus{}, ErrCheckinUnsupported
	}
	base, err := c.base(account.Region)
	if err != nil {
		return CheckinStatus{}, err
	}
	if account.AccessToken == "" {
		return CheckinStatus{}, errors.New("credential has no access token")
	}
	account = c.billingAccount(account)
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	endpoint := base + "/billing/meter/checkin-activity-status"
	resp, err := c.request(ctx, http.MethodPost, endpoint, []byte("{}"), &account)
	if err != nil {
		return CheckinStatus{}, err
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		return CheckinStatus{}, err
	}
	data, _, _, err := decodeEnvelope(raw)
	if err != nil {
		return CheckinStatus{}, err
	}
	var payload struct {
		Active              *bool           `json:"active"`
		TodayCheckedIn      *bool           `json:"today_checked_in"`
		TodayCheckedInCamel *bool           `json:"todayCheckedIn"`
		DailyCredit         json.RawMessage `json:"daily_credit"`
		TodayCredit         json.RawMessage `json:"today_credit"`
		TomorrowCredit      json.RawMessage `json:"tomorrow_credit"`
		StreakDays          int             `json:"streak_days"`
		CumulativeDays      int             `json:"cumulative_days"`
		TotalCredits        json.RawMessage `json:"total_credits"`
		ActivityName        string          `json:"activity_name"`
		ThemeName           string          `json:"theme_name"`
		StartTime           string          `json:"start_time"`
		EndTime             string          `json:"end_time"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return CheckinStatus{}, fmt.Errorf("invalid checkin status payload: %w", err)
	}
	if payload.Active == nil {
		return CheckinStatus{}, errors.New("checkin status missing active field")
	}
	checked := payload.TodayCheckedIn
	if checked == nil {
		checked = payload.TodayCheckedInCamel
	}
	if *payload.Active && checked == nil {
		return CheckinStatus{}, errors.New("checkin status missing today_checked_in field")
	}
	out := CheckinStatus{
		Active:         *payload.Active,
		TodayCheckedIn: checked != nil && *checked,
		StreakDays:     payload.StreakDays,
		CumulativeDays: payload.CumulativeDays,
		ActivityName:   strings.TrimSpace(payload.ActivityName),
		ThemeName:      strings.TrimSpace(payload.ThemeName),
		StartTime:      strings.TrimSpace(payload.StartTime),
		EndTime:        strings.TrimSpace(payload.EndTime),
	}
	if v, ok := quotaNumber(payload.DailyCredit); ok {
		out.DailyCredit = &v
	}
	if v, ok := quotaNumber(payload.TodayCredit); ok {
		out.TodayCredit = &v
	}
	if v, ok := quotaNumber(payload.TomorrowCredit); ok {
		out.TomorrowCredit = &v
	}
	if v, ok := quotaNumber(payload.TotalCredits); ok {
		out.TotalCredits = &v
	}
	return out, nil
}

// DailyCheckin 先只读探测活动状态；仅当活动开启且今日未签时调用 /v2/billing/meter/daily-checkin。
func (c *Client) DailyCheckin(ctx context.Context, account credential.Credential) (CheckinOutcome, error) {
	if strings.TrimSpace(account.EnterpriseID) != "" {
		return CheckinOutcome{}, ErrCheckinUnsupported
	}
	status, err := c.CheckinStatus(ctx, account)
	if err != nil {
		return CheckinOutcome{}, err
	}
	if !status.Active {
		return CheckinOutcome{
			Outcome: CheckinOutcomeInactive,
			EndTime: status.EndTime,
			Message: "签到活动未开启",
		}, nil
	}
	if status.TodayCheckedIn {
		return CheckinOutcome{
			Outcome:        CheckinOutcomeAlready,
			StreakDays:     status.StreakDays,
			CumulativeDays: status.CumulativeDays,
			TotalCredits:   status.TotalCredits,
			EndTime:        status.EndTime,
			Message:        "今日已签到",
		}, nil
	}
	base, err := c.base(account.Region)
	if err != nil {
		return CheckinOutcome{}, err
	}
	account = c.billingAccount(account)
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	endpoint := base + "/v2/billing/meter/daily-checkin"
	resp, err := c.request(ctx, http.MethodPost, endpoint, []byte("{}"), &account)
	if err != nil {
		return CheckinOutcome{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil {
		return CheckinOutcome{}, err
	}
	if len(raw) > 1<<20 {
		return CheckinOutcome{}, errors.New("checkin response exceeded 1 MiB")
	}
	return classifyCheckinResponse(resp.StatusCode, raw, status)
}

func classifyCheckinResponse(httpStatus int, raw []byte, preStatus CheckinStatus) (CheckinOutcome, error) {
	trimmed := bytes.TrimSpace(raw)
	if httpStatus == http.StatusUnauthorized {
		return CheckinOutcome{}, &UpstreamError{StatusCode: httpStatus}
	}
	if httpStatus >= 200 && httpStatus < 300 && bytes.Equal(trimmed, []byte("null")) {
		return CheckinOutcome{
			Outcome:        CheckinOutcomeAlready,
			StreakDays:     preStatus.StreakDays,
			CumulativeDays: preStatus.CumulativeDays,
			TotalCredits:   preStatus.TotalCredits,
			EndTime:        preStatus.EndTime,
			Message:        "今日已签到",
		}, nil
	}
	var env struct {
		Code    json.RawMessage `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		if httpStatus >= 500 {
			return CheckinOutcome{Outcome: CheckinOutcomeRetryable, Message: "上游服务暂不可用"}, &UpstreamError{StatusCode: httpStatus}
		}
		return CheckinOutcome{}, fmt.Errorf("invalid checkin response: %w", err)
	}
	code := -1
	if !isJSONNull(env.Code) {
		var number int
		if json.Unmarshal(env.Code, &number) == nil {
			code = number
		} else {
			var text string
			if json.Unmarshal(env.Code, &text) == nil {
				if n, convErr := fmt.Sscanf(strings.TrimSpace(text), "%d", &number); convErr == nil && n == 1 {
					code = number
				}
			}
		}
	}
	msg := strings.TrimSpace(env.Msg)
	if msg == "" {
		msg = strings.TrimSpace(env.Message)
	}
	if httpStatus == http.StatusForbidden && code == 11140 {
		return CheckinOutcome{}, &UpstreamError{StatusCode: httpStatus, Code: code, Message: msg}
	}
	if httpStatus == http.StatusForbidden {
		return CheckinOutcome{}, &UpstreamError{StatusCode: httpStatus, Code: code, Message: msg}
	}

	// 1) 并发处理中（需退避复查，不能判已签或盲目视为成功）
	if httpStatus == http.StatusTooManyRequests && code == 10001 && isCheckinPendingMessage(msg) {
		return CheckinOutcome{Outcome: CheckinOutcomePending, Message: "请求处理中"}, &UpstreamError{StatusCode: httpStatus, Code: code, Message: msg}
	}
	// 2) 明确失败 / 瞬时拒绝（如 10001「签到失败，请稍后重试」或 5xx）
	if isCheckinFailureMessage(msg) || httpStatus >= 500 || httpStatus == http.StatusTooManyRequests {
		return CheckinOutcome{Outcome: CheckinOutcomeRetryable, Message: "签到遇到瞬时错误"}, &UpstreamError{StatusCode: httpStatus, Code: code, Message: msg}
	}
	// 3) 幂等已签到（含 code=0+「今天已签到」及 200/400/409+10001/14001）
	if isCheckinAlreadyMessage(httpStatus, code, msg) {
		return CheckinOutcome{
			Outcome:        CheckinOutcomeAlready,
			StreakDays:     preStatus.StreakDays,
			CumulativeDays: preStatus.CumulativeDays,
			TotalCredits:   preStatus.TotalCredits,
			EndTime:        preStatus.EndTime,
			Message:        "今日已签到",
		}, nil
	}
	// 4) 成功领取
	if httpStatus >= 200 && httpStatus < 300 && code == 0 {
		var data struct {
			Credit         json.RawMessage `json:"credit"`
			Credits        json.RawMessage `json:"credits"`
			Reward         json.RawMessage `json:"reward"`
			Amount         json.RawMessage `json:"amount"`
			CreditDelayed  bool            `json:"credit_delayed"`
			CreditDelayedC bool            `json:"creditDelayed"`
			StreakDays     int             `json:"streak_days"`
			CumulativeDays int             `json:"cumulative_days"`
		}
		_ = json.Unmarshal(env.Data, &data)
		out := CheckinOutcome{
			Outcome:        CheckinOutcomeChecked,
			CreditDelayed:  data.CreditDelayed || data.CreditDelayedC,
			StreakDays:     data.StreakDays,
			CumulativeDays: data.CumulativeDays,
			EndTime:        preStatus.EndTime,
			Message:        "签到成功",
		}
		if out.StreakDays == 0 {
			out.StreakDays = preStatus.StreakDays
		}
		for _, cand := range []json.RawMessage{data.Credit, data.Credits, data.Reward, data.Amount} {
			if v, ok := quotaNumber(cand); ok {
				out.Credit = &v
				break
			}
		}
		return out, nil
	}
	return CheckinOutcome{}, &UpstreamError{StatusCode: httpStatus, Code: code, Message: msg}
}

func isCheckinPendingMessage(msg string) bool {
	return strings.Contains(msg, "处理中") || strings.Contains(strings.ToLower(msg), "processing")
}

func isCheckinFailureMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "失败") || strings.Contains(msg, "稍后重试") || strings.Contains(lower, "retry") || strings.Contains(lower, "failed")
}

func isCheckinAlreadyMessage(httpStatus, code int, msg string) bool {
	if httpStatus != 0 && (httpStatus < 200 || httpStatus >= 300) && httpStatus != http.StatusBadRequest && httpStatus != http.StatusConflict {
		return false
	}
	lower := strings.ToLower(msg)
	if strings.Contains(msg, "已签") || strings.Contains(msg, "已领") || strings.Contains(lower, "already") {
		return true
	}
	return (code == 10001 || code == 14001) && strings.TrimSpace(msg) == ""
}
