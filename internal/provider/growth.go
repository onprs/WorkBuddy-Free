package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/onprs/workbuddy-free/internal/credential"
)

// WelfareReport 汇总一次轻量个人福利维护结果（仅在中国区个人账号且启用福利维护时触发）。
type WelfareReport struct {
	ClaimedCredits int64    `json:"claimed_credits"`
	Actions        []string `json:"actions,omitempty"`
	StreakDays     int      `json:"streak_days,omitempty"`
}

func isFatalAuthError(err error) bool {
	var upstream *UpstreamError
	if !errors.As(err, &upstream) {
		return false
	}
	return upstream.StatusCode == http.StatusUnauthorized || (upstream.StatusCode == http.StatusForbidden && upstream.Code == 11140)
}

func (c *Client) growthRequest(ctx context.Context, method, path string, body []byte, account credential.Credential) (json.RawMessage, error) {
	base, err := c.base(account.Region)
	if err != nil {
		return nil, err
	}
	if account.AccessToken == "" {
		return nil, errors.New("credential has no access token")
	}
	account = c.billingAccount(account)
	if c.ControlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
	}
	resp, err := c.request(ctx, method, base+path, body, &account)
	if err != nil {
		return nil, err
	}
	raw, err := readJSONResponse(resp)
	if err != nil {
		return nil, err
	}
	data, _, _, err := decodeEnvelope(raw)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// RunPersonalWelfare 执行中国区个人账号安全、无消耗 Token 的官方福利巡检：
// 1. 活动补偿检测与领取（compensation-status -> claim-compensation）
// 2. 猫猫旅行状态检查、到站领奖及空闲派出（已领养或有待领 first_buddy 时）
// 3. 免费抽奖检查与抽取（lottery/summary -> draw）
// 4. 已达成但未领取的成长任务补领（tasks -> tasks/{code}/claim）
// 5. 连登达标里程碑兑换（streak -> redeem）
// 6. 可选发一条轻量对话活跃上报（/v2/report，不调用模型）以保持连登天数
func (c *Client) RunPersonalWelfare(ctx context.Context, account credential.Credential, reportActivity bool) (WelfareReport, error) {
	if account.Region != "cn" || strings.TrimSpace(account.EnterpriseID) != "" {
		return WelfareReport{}, ErrCheckinUnsupported
	}
	report := WelfareReport{}

	// 1. 活动补偿（只读探测到 active && !claimed 时才领）
	if compData, err := c.growthRequest(ctx, http.MethodPost, "/billing/meter/compensation-status", []byte("{}"), account); err == nil {
		var comp struct {
			Active  bool  `json:"active"`
			Claimed bool  `json:"claimed"`
			Credit  int64 `json:"credit_num"`
		}
		if json.Unmarshal(compData, &comp) == nil && comp.Active && !comp.Claimed {
			if claimed, cerr := c.growthRequest(ctx, http.MethodPost, "/billing/meter/claim-compensation", []byte("{}"), account); cerr == nil {
				var res struct {
					Credit int64 `json:"credit"`
				}
				_ = json.Unmarshal(claimed, &res)
				gain := res.Credit
				if gain <= 0 {
					gain = comp.Credit
				}
				report.ClaimedCredits += gain
				report.Actions = append(report.Actions, fmt.Sprintf("领取活动补偿 +%d", gain))
			} else if isFatalAuthError(cerr) {
				return report, cerr
			}
		}
	} else if isFatalAuthError(err) {
		return report, err
	}

	// 2. 扫描并补领已达成但未领的成长任务（不模拟完成未做任务）
	if tasksData, err := c.growthRequest(ctx, http.MethodGet, "/v2/activity/growth/tasks", nil, account); err == nil {
		var list struct {
			Tasks []struct {
				Code              string `json:"task_code"`
				Title             string `json:"title"`
				AcceptStatus      string `json:"accept_status"`
				ClaimedButtonText string `json:"claimed_button_text"`
				HasReward         bool   `json:"has_reward"`
				Locked            bool   `json:"locked"`
				RewardCredit      int64  `json:"reward_credit"`
				Progress          *struct {
					Current int64 `json:"current"`
					Target  int64 `json:"target"`
				} `json:"progress"`
			} `json:"tasks"`
		}
		if json.Unmarshal(tasksData, &list) == nil {
			for _, task := range list.Tasks {
				if !task.HasReward || task.Locked || task.Code == "" || task.AcceptStatus == "claimed" || (task.AcceptStatus == "completed" && task.ClaimedButtonText == "已完成") {
					continue
				}
				ready := task.Progress != nil && task.Progress.Target > 0 && task.Progress.Current >= task.Progress.Target
				if !ready {
					continue
				}
				claimPath := "/activity/growth/tasks/" + url.PathEscape(task.Code) + "/claim"
				if cdata, cerr := c.growthRequest(ctx, http.MethodPost, claimPath, []byte("{}"), account); cerr == nil {
					var res struct {
						AlreadyClaimed bool  `json:"already_claimed"`
						Credit         int64 `json:"credit"`
					}
					_ = json.Unmarshal(cdata, &res)
					if !res.AlreadyClaimed && res.Credit > 0 {
						report.ClaimedCredits += res.Credit
						report.Actions = append(report.Actions, fmt.Sprintf("补领任务「%s」+%d", task.Title, res.Credit))
					}
				} else if isFatalAuthError(cerr) {
					return report, cerr
				}
			}
		}
	} else if isFatalAuthError(err) {
		return report, err
	}

	// 3. 每日轻量活跃上报（点亮成长中心连登，零 Token 消耗）
	if reportActivity && account.UID != "" {
		if rerr := c.reportChatActivity(ctx, account); rerr == nil {
			report.Actions = append(report.Actions, "上报每日活跃")
		} else if isFatalAuthError(rerr) {
			return report, rerr
		}
	}

	// 4. 连登里程碑检查与兑换（7d / 14d / 28d）
	if streakData, err := c.growthRequest(ctx, http.MethodGet, "/activity/growth/streak", nil, account); err == nil {
		var streak struct {
			Streak struct {
				Days int `json:"days"`
			} `json:"streak"`
			RedemptionStatus struct {
				Tier7Status  string `json:"tier_7d_status"`
				Tier14Status string `json:"tier_14d_status"`
				Tier28Status string `json:"tier_28d_status"`
				Tiers        []struct {
					Tier   string `json:"tier"`
					Credit int64  `json:"credit"`
				} `json:"tiers"`
			} `json:"redemption_status"`
		}
		if json.Unmarshal(streakData, &streak) == nil {
			report.StreakDays = streak.Streak.Days
			statusMap := map[string]string{
				"7d":  streak.RedemptionStatus.Tier7Status,
				"14d": streak.RedemptionStatus.Tier14Status,
				"28d": streak.RedemptionStatus.Tier28Status,
			}
			for _, tier := range streak.RedemptionStatus.Tiers {
				st := statusMap[tier.Tier]
				if st == "claimable" || st == "unlocked" || st == "available" {
					body, _ := json.Marshal(map[string]string{"tier": tier.Tier})
					if rdata, rerr := c.growthRequest(ctx, http.MethodPost, "/activity/growth/redeem", body, account); rerr == nil {
						var redeemed struct {
							CreditGranted int64 `json:"credit_granted"`
						}
						_ = json.Unmarshal(rdata, &redeemed)
						gain := redeemed.CreditGranted
						if gain <= 0 {
							gain = tier.Credit
						}
						report.ClaimedCredits += gain
						report.Actions = append(report.Actions, fmt.Sprintf("兑换连登 %s +%d", tier.Tier, gain))
					} else if isFatalAuthError(rerr) {
						return report, rerr
					}
				}
			}
		}
	} else if isFatalAuthError(err) {
		return report, err
	}

	// 5. 猫猫领养与旅行：无猫时尝试领养首只，已领养时查状态 -> 到站领奖 -> 空闲则派出
	if buddyData, err := c.growthRequest(ctx, http.MethodGet, "/activity/growth/buddy/info", nil, account); err == nil {
		var info struct {
			Buddy any `json:"buddy"`
		}
		if json.Unmarshal(buddyData, &info) == nil {
			if info.Buddy == nil {
				_, _ = c.growthRequest(ctx, http.MethodPost, "/activity/growth/buddy/agreement", []byte("{}"), account)
				if fdata, ferr := c.growthRequest(ctx, http.MethodPost, "/activity/growth/buddy/first", []byte("{}"), account); ferr == nil {
					var adopted struct {
						Credit int64 `json:"credit"`
					}
					_ = json.Unmarshal(fdata, &adopted)
					info.Buddy = struct{}{}
					if adopted.Credit > 0 {
						report.ClaimedCredits += adopted.Credit
						report.Actions = append(report.Actions, fmt.Sprintf("领养首只 Buddy +%d", adopted.Credit))
					} else {
						report.Actions = append(report.Actions, "领养首只 Buddy")
					}
				} else if isFatalAuthError(ferr) {
					return report, ferr
				}
			}
			if info.Buddy != nil {
				if travelData, terr := c.growthRequest(ctx, http.MethodGet, "/activity/growth/buddy/travel/status", nil, account); terr == nil {
					var travel struct {
						State             string `json:"state"`
						RecordID          int64  `json:"record_id"`
						DailyLimitReached bool   `json:"daily_limit_reached"`
						RewardCredit      int64  `json:"reward_credit"`
					}
					if json.Unmarshal(travelData, &travel) == nil {
						if travel.State == "arrived" && travel.RecordID > 0 {
							claimBody, _ := json.Marshal(map[string]int64{"record_id": travel.RecordID})
							if cdata, cerr := c.growthRequest(ctx, http.MethodPost, "/activity/growth/buddy/travel/claim", claimBody, account); cerr == nil {
								var claimed struct {
									RewardCredit int64 `json:"reward_credit"`
								}
								_ = json.Unmarshal(cdata, &claimed)
								gain := claimed.RewardCredit
								if gain <= 0 {
									gain = travel.RewardCredit
								}
								report.ClaimedCredits += gain
								report.Actions = append(report.Actions, fmt.Sprintf("收取猫猫旅行奖励 +%d", gain))
								travel.State = "idle"
							} else if isFatalAuthError(cerr) {
								return report, cerr
							}
						}
						if travel.State == "idle" && !travel.DailyLimitReached {
							if _, derr := c.growthRequest(ctx, http.MethodPost, "/activity/growth/buddy/travel/depart", []byte("{}"), account); derr == nil {
								report.Actions = append(report.Actions, "派出猫猫旅行")
							} else if isFatalAuthError(derr) {
								return report, derr
							}
						}
					}
				} else if isFatalAuthError(terr) {
					return report, terr
				}
			}
		}
	} else if isFatalAuthError(err) {
		return report, err
	}

	// 6. 免费抽奖检查与消耗
	chances, lerr := c.lotteryChances(ctx, account)
	if isFatalAuthError(lerr) {
		return report, lerr
	}
	for i := 0; i < chances && i < 10; i++ {
		ddata, derr := c.growthRequest(ctx, http.MethodPost, "/activity/growth/lottery/draw", []byte("{}"), account)
		if derr != nil {
			if isFatalAuthError(derr) {
				return report, derr
			}
			break
		}
		var draw struct {
			Credit int64  `json:"credit"`
			Reward int64  `json:"reward_credit"`
			Name   string `json:"prize_name"`
		}
		_ = json.Unmarshal(ddata, &draw)
		gain := max(draw.Credit, draw.Reward)
		report.ClaimedCredits += gain
		if gain > 0 {
			report.Actions = append(report.Actions, fmt.Sprintf("抽奖获得 +%d", gain))
		} else if draw.Name != "" {
			report.Actions = append(report.Actions, "抽奖: "+draw.Name)
		} else {
			report.Actions = append(report.Actions, "完成1次抽奖")
		}
	}

	return report, nil
}

func (c *Client) lotteryChances(ctx context.Context, account credential.Credential) (int, error) {
	if data, err := c.growthRequest(ctx, http.MethodGet, "/activity/growth/lottery/summary", nil, account); err == nil {
		var s struct {
			Chances int `json:"chances"`
		}
		if json.Unmarshal(data, &s) == nil && s.Chances > 0 {
			return s.Chances, nil
		}
	} else if isFatalAuthError(err) {
		return 0, err
	}
	if data, err := c.growthRequest(ctx, http.MethodGet, "/activity/growth/lottery/chances", nil, account); err == nil {
		var s struct {
			Balance int `json:"balance"`
		}
		if json.Unmarshal(data, &s) == nil && s.Balance > 0 {
			return s.Balance, nil
		}
	} else if isFatalAuthError(err) {
		return 0, err
	}
	return 0, nil
}

func (c *Client) reportChatActivity(ctx context.Context, account credential.Credential) error {
	nowMS := time.Now().UnixMilli()
	convID := uuid.NewString()
	reqID, err := newHexUUID()
	if err != nil {
		return err
	}
	payload := []map[string]any{{
		"eventCode":             "chat_request_send",
		"timestamp":             nowMS,
		"reportDelay":           0,
		"mode":                  "craft",
		"conversationId":        convID,
		"requestId":             reqID,
		"inputLength":           8,
		"requestModelId":        "deepseek-v4.1-flash",
		"requestModelName":      "DeepSeek V4.1 Flash",
		"isPlan":                false,
		"isAutoExecuteTerminal": false,
		"isAutoModify":          false,
		"codebaseEnable":        false,
		"maxToken":              0,
		"maxSteps":              0,
		"temperature":           0,
		"maxRetries":            0,
		"mentionContexts":       []any{},
		"knowledgeId":           []any{},
		"knowledgeName":         []any{},
		"codebaseId":            "",
		"mentionContextCount":   0,
		"command":               "",
		"expertId":              "",
		"recommendId":           "",
		"skillId":               "",
		"skillCount":            0,
		"totalCount":            0,
		"fileUri":               "",
		"presentAt":             nowMS,
		"traceId":               "",
		"rootRequestId":         reqID,
		"parentConversationId":  convID,
		"agentName":             "default",
		"agentType":             "conversation",
		"userId":                account.UID,
	}}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = c.growthRequest(ctx, http.MethodPost, "/v2/report", raw, account)
	return err
}
