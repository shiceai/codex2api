package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/notify"
)

// 额度告警（"设置 → 通知"的"账号额度快用完""号池额度快用完"和"额度告警线"）：单个启用账号或启用账号合计的
// credit（订阅、有效的试用和奖励，不含超额付费）用到某一档告警线时通知一次。
//
// 什么时候查：后台刷新额度后（relay 的 EventQuotaRefreshed）、管理端改了账号重新加载号池后、改了通知设置后。
// 发过的档位存在 settings 的 quota_alert_state 键，重启、升级后不重复发；用量降回告警线以下（重置、加了账号）后
// 档位跟着降，再用到告警线时重新通知。事件关着时不发也不记，打开后按当时的用量补发一次。

const quotaAlertStateKey = "quota_alert_state"

// quotaAlertState 是各账号和号池已经通知到哪一档（告警线的百分比），0 表示还没到任何一档。
type quotaAlertState struct {
	Accounts map[int64]int `json:"accounts,omitempty"`
	Pool     int           `json:"pool,omitempty"`
}

// quotaAccount 是检查额度告警用的账号信息。
type quotaAccount struct {
	ID      int64
	Label   string // 通知里的写法（名称和打码邮箱）
	Credits kiro.Credits
}

// quotaLevel 返回 used/limit 达到的最高一档告警线，一档都没到时为 0。
func quotaLevel(levels []int, used, limit float64) int {
	pct := used / limit * 100
	reached := 0
	for _, l := range levels {
		if pct >= float64(l) {
			reached = l
		}
	}
	return reached
}

// planQuotaAlerts 按告警线和已通知的档位算出这次要发的通知和新的状态（不改 prev）。accounts 只含知道额度的启用账号。
func planQuotaAlerts(levels []int, accounts []quotaAccount, prev quotaAlertState, accountOn, poolOn bool) ([]notify.Message, quotaAlertState) {
	next := quotaAlertState{Accounts: map[int64]int{}, Pool: prev.Pool}
	var msgs []notify.Message
	var sum kiro.Credits
	var exhausted int
	var earliest time.Time
	for _, a := range accounts {
		c := a.Credits
		sum.Used += c.Used
		sum.Limit += c.Limit
		if c.Used >= c.Limit {
			exhausted++
		}
		if !c.ResetAt.IsZero() && (earliest.IsZero() || c.ResetAt.Before(earliest)) {
			earliest = c.ResetAt
		}
		level := prev.Accounts[a.ID]
		if accountOn {
			reached := quotaLevel(levels, c.Used, c.Limit)
			if reached > level {
				msgs = append(msgs, accountQuotaMessage(a, reached))
			}
			level = reached
		}
		if level > 0 {
			next.Accounts[a.ID] = level
		}
	}
	if poolOn && len(accounts) > 0 {
		reached := quotaLevel(levels, sum.Used, sum.Limit)
		if reached > prev.Pool {
			msgs = append(msgs, poolQuotaMessage(sum, reached, len(accounts), exhausted, earliest))
		}
		next.Pool = reached
	}
	return msgs, next
}

func accountQuotaMessage(a quotaAccount, level int) notify.Message {
	title, impact := "账号额度快用完", "用完后这个账号冷却到重置，请求换其它账号"
	if level >= 100 {
		title, impact = "账号额度已用完", "这个账号冷却到重置，请求换其它账号"
	}
	return notify.Message{
		Event: notify.EventQuotaAccount, Title: title,
		Fields: []notify.Field{
			{Label: "账号", Value: a.Label},
			{Label: "已用", Value: creditsUsedText(a.Credits.Used, a.Credits.Limit)},
			{Label: "告警线", Value: fmt.Sprintf("%d%%", level)},
			{Label: "重置时间", Time: a.Credits.ResetAt},
			{Label: "影响", Value: impact},
		},
	}
}

func poolQuotaMessage(sum kiro.Credits, level, accounts, exhausted int, earliest time.Time) notify.Message {
	title, impact := "号池额度快用完", "全部用完后请求会因没有可用账号失败，直到有账号重置"
	if level >= 100 {
		title, impact = "号池额度已用完", "请求会因没有可用账号失败，直到有账号重置"
	}
	count := fmt.Sprintf("%d 个", accounts)
	if exhausted > 0 {
		count += fmt.Sprintf("，已用完 %d 个", exhausted)
	}
	return notify.Message{
		Event: notify.EventQuotaPool, Title: title,
		Fields: []notify.Field{
			{Label: "合计已用", Value: creditsUsedText(sum.Used, sum.Limit)},
			{Label: "告警线", Value: fmt.Sprintf("%d%%", level)},
			{Label: "启用账号", Value: count},
			{Label: "最早重置", Time: earliest},
			{Label: "影响", Value: impact},
		},
	}
}

// creditsUsedText 写成"1,820.5 / 2,000 credit（91%）"，百分比向下取整（没到 95% 的不写成 95%）。
func creditsUsedText(used, limit float64) string {
	return fmt.Sprintf("%s / %s credit（%d%%）", creditText(used), creditText(limit), int(math.Floor(used/limit*100)))
}

// creditText 保留至多两位小数，整数部分加千分位。
func creditText(v float64) string {
	s := strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
	intPart, frac, _ := strings.Cut(s, ".")
	neg := strings.HasPrefix(intPart, "-")
	intPart = strings.TrimPrefix(intPart, "-")
	var b strings.Builder
	for i, r := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	out := b.String()
	if neg {
		out = "-" + out
	}
	if frac != "" {
		out += "." + frac
	}
	return out
}

// checkQuotaAlerts 按号池里启用账号当前的额度检查额度告警，要发的交给通知队列，状态有变就落库。
func (s *Service) checkQuotaAlerts(ctx context.Context) {
	s.quotaAlertMu.Lock()
	defer s.quotaAlertMu.Unlock()
	settings, err := notifySetting.load(ctx, s.store)
	if err != nil {
		slog.WarnContext(ctx, "检查额度告警时读通知设置失败", "err", err)
		return
	}
	prev, err := s.loadQuotaAlertState(ctx)
	if err != nil {
		slog.WarnContext(ctx, "读额度告警状态失败", "err", err)
		return
	}
	var accounts []quotaAccount
	for _, a := range s.relay.Accounts() {
		c, ok := a.Credits()
		if !ok || c.Limit <= 0 {
			continue
		}
		label := notify.AccountLabel(a.Name, a.Email)
		if a.Name == "" && a.Email == "" {
			label = kiro.MaskKey(a.APIKey)
		}
		accounts = append(accounts, quotaAccount{ID: a.ID, Label: label, Credits: c})
	}
	msgs, next := planQuotaAlerts(settings.QuotaLevels, accounts, prev,
		settings.Enabled(notify.EventQuotaAccount), settings.Enabled(notify.EventQuotaPool))
	for _, m := range msgs {
		s.notifier.Notify(m)
	}
	if sameQuotaAlertState(prev, next) {
		return
	}
	raw, _ := json.Marshal(next)
	if err := s.store.SetSetting(ctx, quotaAlertStateKey, string(raw)); err != nil {
		slog.WarnContext(ctx, "保存额度告警状态失败", "err", err)
	}
}

func (s *Service) loadQuotaAlertState(ctx context.Context) (quotaAlertState, error) {
	var st quotaAlertState
	raw, ok, err := s.store.GetSetting(ctx, quotaAlertStateKey)
	if err != nil || !ok {
		return st, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		slog.WarnContext(ctx, "库里的额度告警状态不是合法 JSON，从头开始", "err", err)
		return quotaAlertState{}, nil
	}
	return st, nil
}

func sameQuotaAlertState(a, b quotaAlertState) bool {
	if a.Pool != b.Pool || len(a.Accounts) != len(b.Accounts) {
		return false
	}
	for id, v := range a.Accounts {
		if b.Accounts[id] != v {
			return false
		}
	}
	return true
}
