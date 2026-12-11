package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 订阅快到期（"设置 → 通知"的"订阅快到期"）：付费套餐的启用账号的订阅到期时间（上游适配给出）在提前天数以内、还没到时通知一次。
// "订阅已过期"是 relay 刷新时发现套餐降成 Free 报出的（EventPlanExpired），不在这里。
//
// 什么时候查：同额度告警（刷新额度后、账号变更后、改了通知设置后），另外每小时查一次，关了后台刷新额度也能按时提醒。
// 通知过的到期时间存在 settings 的 plan_alert_state 键，重启、升级后不重复发；续费后到期时间变了，下次快到期时重新通知。
// 事件关着时不发也不记，打开后对提前天数以内的补发一次。

const (
	planAlertStateKey = "plan_alert_state"
	planAlertEvery    = time.Hour
)

// planAccount 是检查订阅快到期用的账号信息。
type planAccount struct {
	ID      int64
	Label   string // 通知里的写法（名称和打码邮箱）
	Plan    string
	Expires time.Time
}

// planExpiringAlerts 按提前天数和已通知的到期时间（账号 → Unix 毫秒）算出这次要发的通知和新的状态（不改 prev）。
// accounts 只含知道到期时间的启用账号；不在里面的账号的状态不留。
func planExpiringAlerts(days int, accounts []planAccount, prev map[int64]int64, now time.Time) ([]notify.Message, map[int64]int64) {
	lead := time.Duration(days) * 24 * time.Hour
	next := map[int64]int64{}
	var msgs []notify.Message
	for _, a := range accounts {
		exp := a.Expires.UnixMilli()
		if prev[a.ID] == exp {
			next[a.ID] = exp
			continue
		}
		if left := a.Expires.Sub(now); left <= 0 || left > lead {
			continue
		}
		msgs = append(msgs, planExpiringMessage(a, now))
		next[a.ID] = exp
	}
	return msgs, next
}

func planExpiringMessage(a planAccount, now time.Time) notify.Message {
	return notify.Message{
		Event: notify.EventPlanExpiring, Title: "账号订阅快到期",
		Fields: []notify.Field{
			{Label: "账号", Value: a.Label},
			{Label: "套餐", Value: a.Plan},
			{Label: "到期时间", Time: a.Expires},
			{Label: "剩余", Value: daysLeftText(a.Expires.Sub(now))},
			{Label: "影响", Value: "到期没续费的话降成 Free，额度和可用模型随之减少"},
		},
	}
}

// daysLeftText 把剩余时长写成"2 天"，不到 1 天的写"不到 1 天"。
func daysLeftText(d time.Duration) string {
	if n := int(d / (24 * time.Hour)); n > 0 {
		return fmt.Sprintf("%d 天", n)
	}
	return "不到 1 天"
}

// checkPlanAlerts 按号池里启用账号的订阅到期时间检查"订阅快到期"，要发的交给通知队列，状态有变就落库。
func (s *Service) checkPlanAlerts(ctx context.Context) {
	s.planAlertMu.Lock()
	defer s.planAlertMu.Unlock()
	settings, err := notifySetting.load(ctx, s.store)
	if err != nil {
		slog.WarnContext(ctx, "检查订阅到期时读通知设置失败", "err", err)
		return
	}
	if !settings.Enabled(notify.EventPlanExpiring) {
		return
	}
	prev, err := s.loadPlanAlertState(ctx)
	if err != nil {
		slog.WarnContext(ctx, "读订阅到期告警状态失败", "err", err)
		return
	}
	var accounts []planAccount
	for _, a := range s.relay.Accounts() {
		if a.PlanExpiresAt <= 0 || a.Tier == upstream.TierFree { // 已是 Free 的不提醒（令牌里可能留着旧订阅）
			continue
		}
		label := notify.AccountLabel(a.Name, a.Email)
		if label == "" {
			label = a.Label()
		}
		accounts = append(accounts, planAccount{ID: a.ID, Label: label, Plan: a.Plan, Expires: time.UnixMilli(a.PlanExpiresAt)})
	}
	msgs, next := planExpiringAlerts(settings.PlanExpiringDays, accounts, prev, time.Now())
	for _, m := range msgs {
		s.notifier.Notify(m)
	}
	if maps.Equal(prev, next) {
		return
	}
	raw, _ := json.Marshal(next)
	if err := s.store.SetSetting(ctx, planAlertStateKey, string(raw)); err != nil {
		slog.WarnContext(ctx, "保存订阅到期告警状态失败", "err", err)
	}
}

func (s *Service) loadPlanAlertState(ctx context.Context) (map[int64]int64, error) {
	st := map[int64]int64{}
	raw, ok, err := s.store.GetSetting(ctx, planAlertStateKey)
	if err != nil || !ok {
		return st, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		slog.WarnContext(ctx, "库里的订阅到期告警状态不是合法 JSON，从头开始", "err", err)
		return map[int64]int64{}, nil
	}
	return st, nil
}

// startPlanAlerts 每小时检查一次订阅快到期：到期提醒只跟时间有关，不能只靠刷新额度触发。
func (s *Service) startPlanAlerts() {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		t := time.NewTicker(planAlertEvery)
		defer t.Stop()
		for {
			select {
			case <-s.bgStop:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				s.checkPlanAlerts(ctx)
				cancel()
			}
		}
	}()
}
