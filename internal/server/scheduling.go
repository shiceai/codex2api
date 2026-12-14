package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/relay"
)

// schedulingView 是调度与容错设置的读写形态，时长除注明的外都以秒为单位，LowQuota 是百分比。
type schedulingView struct {
	// ConcurrencyFree、ConcurrencyPro、ConcurrencyUltra 是按套餐档次的默认并发上限（见 pool.TierConcurrency）。
	// Concurrency 是升级前统一的上限：读到只有它的设置时三档都用它（见 UnmarshalJSON），保存时写成 Pro 档，
	// 撤销在线升级后的旧版本照样能读。
	ConcurrencyFree     int  `json:"concurrency_free"`
	ConcurrencyPro      int  `json:"concurrency_pro"`
	ConcurrencyUltra    int  `json:"concurrency_ultra"`
	Concurrency         int  `json:"concurrency"`
	SlotWait            int  `json:"slot_wait"`
	MaxAttempts         int  `json:"max_attempts"`
	CooldownWait        int  `json:"cooldown_wait"`
	RateLimitBase       int  `json:"rate_limit_base"`
	RateLimitMax        int  `json:"rate_limit_max"`
	ServerErrorCooldown int  `json:"server_error_cooldown"`
	QuotaRefresh        int  `json:"quota_refresh"`
	LowQuota            int  `json:"low_quota"`
	StreamIdle          int  `json:"stream_idle"`
	RequireProxy        bool `json:"require_proxy"`
	// Strategy 是选号方式（pool.Strategy*）。ResetWindow、ResetToleranceMinutes 是重置优先比较的窗口
	// （pool.ResetWindow*）和容差（分钟，见 pool.ResetFirst），旧库里没有时按默认（长周期、0）。
	Strategy              string `json:"strategy"`
	ResetWindow           string `json:"reset_window"`
	ResetToleranceMinutes int    `json:"reset_tolerance_minutes"`
	// Sticky 是旧的会话粘性开关，保留给撤销在线升级后的旧版本读：StickyMode 不是关闭时为 true。
	// StickyMode 是会话粘性的方式（relay.Sticky*），旧库里没有时按 Sticky 换算，见 UnmarshalJSON。
	Sticky     bool   `json:"sticky"`
	StickyMode string `json:"sticky_mode"`
	StickyTTL  int    `json:"sticky_ttl"`
	// TOSPause、TOSPauseHours 是封禁后全池暂停的开关和时长（小时），见 relay.Policy.TOSPause。
	TOSPause      bool `json:"tos_pause"`
	TOSPauseHours int  `json:"tos_pause_hours"`
	// UpstreamWebSocket 是上游 WebSocket 的开关（见 relay.Policy.UpstreamWebSocket），旧库里没有时按默认（开）。
	// UpstreamWebSocketWaitMs 是新对话最多等连接建好的毫秒数（见 relay.Policy.UpstreamWebSocketWait），旧库里没有时按默认。
	UpstreamWebSocket       bool `json:"upstream_websocket"`
	UpstreamWebSocketWaitMs int  `json:"upstream_websocket_wait_ms"`
	// KeyQueue、KeyQueueWait 是 API Key 并发满了时每个 Key 最多排队的请求数和最多等的秒数（见 relay.Policy.KeyQueue），
	// 旧库里没有时按默认。
	KeyQueue     int `json:"key_queue"`
	KeyQueueWait int `json:"key_queue_wait"`
	// WindowOpen* 是定时开窗（见 relay.WindowOpenSchedule）：开关、cron 表达式（可以几条）、用的模型、按哪个时区算
	// （管理端保存时填浏览器的时区）。
	WindowOpenEnabled  bool     `json:"window_open_enabled"`
	WindowOpenCron     []string `json:"window_open_cron"`
	WindowOpenModel    string   `json:"window_open_model"`
	WindowOpenTimezone string   `json:"window_open_timezone"`
	// TimezoneRewrite、TimezoneDefault 是按出口改写客户端时区的开关和默认时区（见 relay.Policy.TimezoneRewrite），
	// 旧库里没有时按默认（开、不设默认时区）。
	TimezoneRewrite bool   `json:"timezone_rewrite"`
	TimezoneDefault string `json:"timezone_default"`
	// ResetCreditAuto、ResetCreditMaxRemaining、ResetCreditLeadMinutes 是自动使用额度重置卡（见 relay.ResetCreditAuto）：
	// 开关、长周期额度剩余不超过多少（百分比）时用、到期前多少分钟用（0 表示不按到期用），旧库里没有时按默认（关、0、60）。
	ResetCreditAuto         bool `json:"reset_credit_auto"`
	ResetCreditMaxRemaining int  `json:"reset_credit_max_remaining"`
	ResetCreditLeadMinutes  int  `json:"reset_credit_lead_minutes"`
}

// schedulingSetting 存在 settings 的 scheduling 键，默认值是 relay.DefaultPolicy。
var schedulingSetting = jsonSetting[schedulingView]{
	key:      "scheduling",
	name:     "调度设置",
	limit:    1 << 16,
	defaults: func() schedulingView { return schedulingFromPolicy(relay.DefaultPolicy()) },
	validate: schedulingView.validate,
}

func secs(d time.Duration) int { return int(d / time.Second) }

func dur(s int) time.Duration { return time.Duration(s) * time.Second }

func schedulingFromPolicy(p relay.Policy) schedulingView {
	return schedulingView{
		ConcurrencyFree:         p.Concurrency.Free,
		ConcurrencyPro:          p.Concurrency.Pro,
		ConcurrencyUltra:        p.Concurrency.Ultra,
		Concurrency:             p.Concurrency.Pro,
		SlotWait:                secs(p.SlotWait),
		MaxAttempts:             p.MaxAttempts,
		CooldownWait:            secs(p.CooldownWait),
		RateLimitBase:           secs(p.RateLimitBase),
		RateLimitMax:            secs(p.RateLimitMax),
		ServerErrorCooldown:     secs(p.ServerErrorCooldown),
		QuotaRefresh:            secs(p.QuotaRefresh),
		LowQuota:                int(math.Round(p.LowQuota * 100)),
		StreamIdle:              secs(p.StreamIdleTimeout),
		RequireProxy:            p.RequireProxy,
		Strategy:                p.Strategy,
		ResetWindow:             p.ResetFirst.Window,
		ResetToleranceMinutes:   int(p.ResetFirst.Tolerance / time.Minute),
		Sticky:                  p.Sticky != relay.StickyOff,
		StickyMode:              p.Sticky,
		StickyTTL:               secs(p.StickyTTL),
		TOSPause:                p.TOSPause,
		TOSPauseHours:           int(p.TOSPauseWindow / time.Hour),
		UpstreamWebSocket:       p.UpstreamWebSocket,
		UpstreamWebSocketWaitMs: int(p.UpstreamWebSocketWait / time.Millisecond),
		KeyQueue:                p.KeyQueue,
		KeyQueueWait:            secs(p.KeyQueueWait),
		WindowOpenEnabled:       p.WindowOpen.Enabled,
		WindowOpenCron:          nonNil(p.WindowOpen.Cron),
		WindowOpenModel:         p.WindowOpen.Model,
		WindowOpenTimezone:      p.WindowOpen.Timezone,
		TimezoneRewrite:         p.TimezoneRewrite,
		TimezoneDefault:         p.TimezoneDefault,
		ResetCreditAuto:         p.ResetCreditAuto.Enabled,
		ResetCreditMaxRemaining: int(math.Round(p.ResetCreditAuto.MaxRemaining * 100)),
		ResetCreditLeadMinutes:  int(p.ResetCreditAuto.Lead / time.Minute),
	}
}

// nonNil 让空列表在 JSON 里是 [] 而不是 null。
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (v schedulingView) policy() relay.Policy {
	return relay.Policy{
		Concurrency:   pool.TierConcurrency{Free: v.ConcurrencyFree, Pro: v.ConcurrencyPro, Ultra: v.ConcurrencyUltra},
		SlotWait:      dur(v.SlotWait),
		MaxAttempts:   v.MaxAttempts,
		CooldownWait:  dur(v.CooldownWait),
		RateLimitBase: dur(v.RateLimitBase),
		RateLimitMax:  dur(v.RateLimitMax),
		// 亚秒级的瞬时 429 重试间隔不在秒制设置项里暴露，用默认值。
		RateLimitRetryDelay:   relay.DefaultPolicy().RateLimitRetryDelay,
		ServerErrorCooldown:   dur(v.ServerErrorCooldown),
		QuotaRefresh:          dur(v.QuotaRefresh),
		LowQuota:              float64(v.LowQuota) / 100,
		StreamIdleTimeout:     dur(v.StreamIdle),
		RequireProxy:          v.RequireProxy,
		Strategy:              v.Strategy,
		ResetFirst:            pool.ResetFirst{Window: v.ResetWindow, Tolerance: time.Duration(v.ResetToleranceMinutes) * time.Minute},
		Sticky:                v.StickyMode,
		StickyTTL:             dur(v.StickyTTL),
		TOSPause:              v.TOSPause,
		TOSPauseWindow:        time.Duration(v.TOSPauseHours) * time.Hour,
		UpstreamWebSocket:     v.UpstreamWebSocket,
		UpstreamWebSocketWait: time.Duration(v.UpstreamWebSocketWaitMs) * time.Millisecond,
		KeyQueue:              v.KeyQueue,
		KeyQueueWait:          dur(v.KeyQueueWait),
		WindowOpen: relay.WindowOpenSchedule{Enabled: v.WindowOpenEnabled, Cron: v.WindowOpenCron,
			Model: v.WindowOpenModel, Timezone: v.WindowOpenTimezone},
		TimezoneRewrite: v.TimezoneRewrite,
		TimezoneDefault: v.TimezoneDefault,
		ResetCreditAuto: relay.ResetCreditAuto{Enabled: v.ResetCreditAuto, MaxRemaining: float64(v.ResetCreditMaxRemaining) / 100,
			Lead: time.Duration(v.ResetCreditLeadMinutes) * time.Minute},
	}
}

// UnmarshalJSON 在已有值上解码，并让 Sticky 和 StickyMode 一致：给了 sticky_mode 时按它设 Sticky；
// 只有旧的 sticky 时（升级前存的设置）按它换算，开着的是严格（新的默认），关着的是关闭。
func (v *schedulingView) UnmarshalJSON(b []byte) error {
	type plain schedulingView
	var given struct {
		Sticky           *bool   `json:"sticky"`
		StickyMode       *string `json:"sticky_mode"`
		Concurrency      *int    `json:"concurrency"`
		ConcurrencyFree  *int    `json:"concurrency_free"`
		ConcurrencyPro   *int    `json:"concurrency_pro"`
		ConcurrencyUltra *int    `json:"concurrency_ultra"`
	}
	if err := json.Unmarshal(b, (*plain)(v)); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &given); err != nil {
		return err
	}
	switch {
	case given.StickyMode != nil:
		v.Sticky = v.StickyMode != relay.StickyOff
	case given.Sticky != nil && *given.Sticky:
		v.StickyMode = relay.StickyStrict
	case given.Sticky != nil:
		v.StickyMode = relay.StickyOff
	}
	// 只给了统一的并发上限（升级前存的设置，或只改这一项的旧客户端）：三档都用它，升级不改变行为。
	if given.Concurrency != nil && given.ConcurrencyFree == nil && given.ConcurrencyPro == nil && given.ConcurrencyUltra == nil {
		v.ConcurrencyFree, v.ConcurrencyPro, v.ConcurrencyUltra = *given.Concurrency, *given.Concurrency, *given.Concurrency
	}
	v.Concurrency = v.ConcurrencyPro
	return nil
}

// validate 检查取值范围。额度刷新间隔 0 表示关闭，
// 开启时 5 分钟到 2 小时：太频繁会给上游添无谓的请求。流式空闲超时 0 表示不断开，开启时 30 秒到 10 分钟：
// 太短会误断正常的长思考。会话粘性的闲置失效 5 分钟到 24 小时。上游 WebSocket 建连最多等 15 秒，再长不如直接走 HTTP。
// 自动用卡的长周期额度阈值最多 50%（再高就是额度还多时就用卡），到期前最多提前一天。
func (v schedulingView) validate() error {
	checks := []struct {
		name     string
		val      int
		min, max int
	}{
		{"concurrency_free", v.ConcurrencyFree, 1, 64},
		{"concurrency_pro", v.ConcurrencyPro, 1, 64},
		{"concurrency_ultra", v.ConcurrencyUltra, 1, 64},
		{"slot_wait", v.SlotWait, 0, 120},
		{"max_attempts", v.MaxAttempts, 1, 10},
		{"cooldown_wait", v.CooldownWait, 0, 120},
		{"rate_limit_base", v.RateLimitBase, 1, 3600},
		{"rate_limit_max", v.RateLimitMax, v.RateLimitBase, 86400},
		{"server_error_cooldown", v.ServerErrorCooldown, 0, 3600},
		{"low_quota", v.LowQuota, 0, 50},
		{"sticky_ttl", v.StickyTTL, 300, 86400},
		{"tos_pause_hours", v.TOSPauseHours, 1, 72},
		{"upstream_websocket_wait_ms", v.UpstreamWebSocketWaitMs, 0, 15000},
		{"key_queue", v.KeyQueue, 0, 100},
		{"key_queue_wait", v.KeyQueueWait, 0, 120},
		{"reset_tolerance_minutes", v.ResetToleranceMinutes, 0, 1440},
		{"reset_credit_max_remaining", v.ResetCreditMaxRemaining, 0, 50},
		{"reset_credit_lead_minutes", v.ResetCreditLeadMinutes, 0, 1440},
	}
	for _, c := range checks {
		if c.val < c.min || c.val > c.max {
			return fmt.Errorf("%s must be between %d and %d", c.name, c.min, c.max)
		}
	}
	switch v.Strategy {
	case pool.StrategyRoundRobin, pool.StrategySmart, pool.StrategyResetFirst:
	default:
		return fmt.Errorf("strategy must be round_robin, smart or reset_first")
	}
	switch v.ResetWindow {
	case pool.ResetWindowLong, pool.ResetWindowShort:
	default:
		return fmt.Errorf("reset_window must be long or short")
	}
	switch v.StickyMode {
	case relay.StickyOff, relay.StickyPreferred, relay.StickyStrict:
	default:
		return fmt.Errorf("sticky_mode must be off, preferred or strict")
	}
	if err := v.validateWindowOpen(); err != nil {
		return err
	}
	if v.QuotaRefresh != 0 && (v.QuotaRefresh < 300 || v.QuotaRefresh > 7200) {
		return fmt.Errorf("quota_refresh must be 0 (off) or between 300 and 7200")
	}
	if v.StreamIdle != 0 && (v.StreamIdle < 30 || v.StreamIdle > 600) {
		return fmt.Errorf("stream_idle must be 0 (off) or between 30 and 600")
	}
	if err := zoneName(v.TimezoneDefault); err != nil {
		return fmt.Errorf("timezone_default: %w", err)
	}
	return nil
}

// loadScheduling 启动时从库加载调度设置并生效。
func (s *Service) loadScheduling(ctx context.Context) error {
	v, err := schedulingSetting.load(ctx, s.store)
	if err != nil {
		return err
	}
	s.relay.SetPolicy(v.policy())
	return nil
}

func (s *Service) adminGetScheduling(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": schedulingFromPolicy(s.relay.Policy()),
		"defaults": schedulingSetting.defaults(),
	})
}

func (s *Service) adminUpdateScheduling(w http.ResponseWriter, r *http.Request) {
	// 缺省的字段保持当前值。
	v, ok := schedulingSetting.update(w, r, s.store, schedulingFromPolicy(s.relay.Policy()))
	if !ok {
		return
	}
	s.relay.SetPolicy(v.policy())
	slog.InfoContext(r.Context(), "已修改调度设置", "settings", v)
	s.adminGetScheduling(w, r)
}
