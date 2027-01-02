package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/upstream"
)

// planView 是上游适配列出的一个套餐（见 upstream.Plan），管理端按它逐个设置默认并发上限。Accounts 是号池里这个套餐的
// 启用账号数，管理端默认只列有账号的套餐。
type planView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Group       string   `json:"group"`
	Codes       []string `json:"codes"`
	Concurrency int      `json:"concurrency"`
	Accounts    int      `json:"accounts"`
}

func planViews(plans []upstream.Plan, accounts []*pool.Account) []planView {
	count := map[string]int{}
	for _, a := range accounts {
		count[a.Tier]++
	}
	out := make([]planView, 0, len(plans))
	for _, p := range plans {
		out = append(out, planView{ID: p.ID, Name: p.Name, Group: p.Group, Codes: nonNil(p.Codes), Concurrency: p.Concurrency,
			Accounts: count[p.ID]})
	}
	return out
}

// schedulingView 是调度与容错设置的读写形态，时长除注明的外都以秒为单位，LowQuota 是百分比。
type schedulingView struct {
	// ConcurrencyPlans 是改过默认并发上限的套餐（套餐 ID 到上限，没列的用适配给的默认值，见 relay.Policy.Concurrency），
	// 保存时整个替换；Concurrency 是没列到的套餐（含还没查到套餐的）的上限。升级前按三档（concurrency_free 等）存的设置
	// 读进 legacy，加载时带到各套餐（见 applyLegacy）。
	ConcurrencyPlans    map[string]int `json:"concurrency_plans"`
	Concurrency         int            `json:"concurrency"`
	SlotWait            int            `json:"slot_wait"`
	MaxAttempts         int            `json:"max_attempts"`
	CooldownWait        int            `json:"cooldown_wait"`
	RateLimitBase       int            `json:"rate_limit_base"`
	RateLimitMax        int            `json:"rate_limit_max"`
	ServerErrorCooldown int            `json:"server_error_cooldown"`
	QuotaRefresh        int            `json:"quota_refresh"`
	LowQuota            int            `json:"low_quota"`
	StreamIdle          int            `json:"stream_idle"`
	RequireProxy        bool           `json:"require_proxy"`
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
	// UpstreamWebSocketWaitMs 是新对话最多等连接建好的毫秒数（见 relay.Policy.UpstreamWebSocketWait），
	// UpstreamWebSocketIdle 是每个账号最多留的空闲连接数（见 relay.Policy.UpstreamWebSocketIdle），旧库里没有时按默认。
	UpstreamWebSocket       bool `json:"upstream_websocket"`
	UpstreamWebSocketWaitMs int  `json:"upstream_websocket_wait_ms"`
	UpstreamWebSocketIdle   int  `json:"upstream_websocket_idle"`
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
	// StripWorkspaceGit 是去掉客户端上报的工作区 Git 信息（见 relay.Policy.StripWorkspaceGit），旧库里没有时按默认（关）。
	StripWorkspaceGit bool `json:"strip_workspace_git"`
	// ResetCreditAuto、ResetCreditMaxRemaining、ResetCreditLeadMinutes 是自动使用额度重置卡（见 relay.ResetCreditAuto）：
	// 开关、长周期额度剩余不超过多少（百分比）时用、到期前多少分钟用（0 表示不按到期用），旧库里没有时按默认（关、0、60）。
	ResetCreditAuto         bool `json:"reset_credit_auto"`
	ResetCreditMaxRemaining int  `json:"reset_credit_max_remaining"`
	ResetCreditLeadMinutes  int  `json:"reset_credit_lead_minutes"`
	// RerouteCooldownHours 是上游把请求换成别的模型后账号这个模型冷却的小时数（见 relay.Policy.RerouteCooldown），
	// 0 表示不冷却，旧库里没有时按默认（24）。
	RerouteCooldownHours int `json:"reroute_cooldown_hours"`
	// ConnectRetries 是请求没发到上游时同一账号最多重试几次（见 relay.Policy.ConnectRetries），旧库里没有时按默认（1）。
	ConnectRetries int `json:"connect_retries"`
	// RepairReasoning 是去掉历史里上游认不出的推理条目（见 relay.Policy.RepairReasoning），旧库里没有时按默认（开）。
	RepairReasoning bool `json:"repair_reasoning"`

	// legacy 是升级前按档次（free、pro、ultra）改过的并发上限（和当时的默认值不同的才有）。
	legacy map[string]int
}

// legacyConcurrency 是升级前三档的默认并发上限：和它相同的是没改过的，升级后用套餐的新默认值。
var legacyConcurrency = map[string]int{"free": 2, "pro": 5, "ultra": 10}

// applyLegacy 把升级前按档次改过的并发上限带到那一档的各个套餐（见 upstream.Plan.Legacy），套餐已经单独设了的不动。
func (v *schedulingView) applyLegacy(plans []upstream.Plan) {
	if len(v.legacy) == 0 {
		return
	}
	set := maps.Clone(v.ConcurrencyPlans)
	if set == nil {
		set = map[string]int{}
	}
	for _, pl := range plans {
		if n, ok := v.legacy[pl.Legacy]; ok {
			if _, done := set[pl.ID]; !done {
				set[pl.ID] = n
			}
		}
	}
	v.ConcurrencyPlans, v.legacy = set, nil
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
		ConcurrencyPlans:        nonNilMap(p.Concurrency.Plans),
		Concurrency:             p.Concurrency.Other,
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
		UpstreamWebSocketIdle:   p.UpstreamWebSocketIdle,
		KeyQueue:                p.KeyQueue,
		KeyQueueWait:            secs(p.KeyQueueWait),
		WindowOpenEnabled:       p.WindowOpen.Enabled,
		WindowOpenCron:          nonNil(p.WindowOpen.Cron),
		WindowOpenModel:         p.WindowOpen.Model,
		WindowOpenTimezone:      p.WindowOpen.Timezone,
		TimezoneRewrite:         p.TimezoneRewrite,
		TimezoneDefault:         p.TimezoneDefault,
		StripWorkspaceGit:       p.StripWorkspaceGit,
		ResetCreditAuto:         p.ResetCreditAuto.Enabled,
		ResetCreditMaxRemaining: int(math.Round(p.ResetCreditAuto.MaxRemaining * 100)),
		ResetCreditLeadMinutes:  int(p.ResetCreditAuto.Lead / time.Minute),
		RerouteCooldownHours:    int(p.RerouteCooldown / time.Hour),
		ConnectRetries:          p.ConnectRetries,
		RepairReasoning:         p.RepairReasoning,
	}
}

// nonNilMap 复制一份（不和设置共用），空的在 JSON 里是 {} 而不是 null。
func nonNilMap(m map[string]int) map[string]int {
	c := maps.Clone(m)
	if c == nil {
		c = map[string]int{}
	}
	return c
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
		Concurrency:   pool.Concurrency{Plans: maps.Clone(v.ConcurrencyPlans), Other: v.Concurrency},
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
		UpstreamWebSocketIdle: v.UpstreamWebSocketIdle,
		KeyQueue:              v.KeyQueue,
		KeyQueueWait:          dur(v.KeyQueueWait),
		WindowOpen: relay.WindowOpenSchedule{Enabled: v.WindowOpenEnabled, Cron: v.WindowOpenCron,
			Model: v.WindowOpenModel, Timezone: v.WindowOpenTimezone},
		TimezoneRewrite:   v.TimezoneRewrite,
		TimezoneDefault:   v.TimezoneDefault,
		StripWorkspaceGit: v.StripWorkspaceGit,
		ResetCreditAuto: relay.ResetCreditAuto{Enabled: v.ResetCreditAuto, MaxRemaining: float64(v.ResetCreditMaxRemaining) / 100,
			Lead: time.Duration(v.ResetCreditLeadMinutes) * time.Minute},
		RerouteCooldown: time.Duration(v.RerouteCooldownHours) * time.Hour,
		ConnectRetries:  v.ConnectRetries,
		RepairReasoning: v.RepairReasoning,
	}
}

// UnmarshalJSON 在已有值上解码，并让 Sticky 和 StickyMode 一致：给了 sticky_mode 时按它设 Sticky；
// 只有旧的 sticky 时（升级前存的设置）按它换算，开着的是严格（新的默认），关着的是关闭。给了 concurrency_plans 时整个
// 替换（不和已有的合并）；没给、只有升级前的三档时把改过的记进 legacy。
func (v *schedulingView) UnmarshalJSON(b []byte) error {
	type plain schedulingView
	var given struct {
		Sticky           *bool           `json:"sticky"`
		StickyMode       *string         `json:"sticky_mode"`
		ConcurrencyPlans json.RawMessage `json:"concurrency_plans"`
		ConcurrencyFree  *int            `json:"concurrency_free"`
		ConcurrencyPro   *int            `json:"concurrency_pro"`
		ConcurrencyUltra *int            `json:"concurrency_ultra"`
	}
	if err := json.Unmarshal(b, &given); err != nil {
		return err
	}
	if given.ConcurrencyPlans != nil {
		v.ConcurrencyPlans = nil
	}
	if err := json.Unmarshal(b, (*plain)(v)); err != nil {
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
	if given.ConcurrencyPlans == nil {
		for tier, n := range map[string]*int{"free": given.ConcurrencyFree, "pro": given.ConcurrencyPro, "ultra": given.ConcurrencyUltra} {
			if n != nil && *n != legacyConcurrency[tier] && *n >= 1 && *n <= 64 {
				if v.legacy == nil {
					v.legacy = map[string]int{}
				}
				v.legacy[tier] = *n
			}
		}
	}
	return nil
}

// validate 检查取值范围。额度刷新间隔 0 表示关闭，
// 开启时 5 分钟到 2 小时：太频繁会给上游添无谓的请求。流式空闲超时 0 表示不断开，开启时 30 秒到 10 分钟：
// 太短会误断正常的长思考。会话粘性的闲置失效 5 分钟到 24 小时。上游 WebSocket 建连最多等 15 秒，再长不如直接走 HTTP；
// 每个账号最多留 64 条空闲连接。
// 自动用卡的长周期额度阈值最多 50%（再高就是额度还多时就用卡），到期前最多提前一天。换模型后的冷却最多 7 天。
// 连不上时最多重试 3 次：一次连接超时最长约 30 秒，再多客户端会先超时。
func (v schedulingView) validate() error {
	checks := []struct {
		name     string
		val      int
		min, max int
	}{
		{"concurrency", v.Concurrency, 1, 64},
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
		{"upstream_websocket_idle", v.UpstreamWebSocketIdle, 1, 64},
		{"key_queue", v.KeyQueue, 0, 100},
		{"key_queue_wait", v.KeyQueueWait, 0, 120},
		{"reset_tolerance_minutes", v.ResetToleranceMinutes, 0, 1440},
		{"reset_credit_max_remaining", v.ResetCreditMaxRemaining, 0, 50},
		{"reset_credit_lead_minutes", v.ResetCreditLeadMinutes, 0, 1440},
		{"reroute_cooldown_hours", v.RerouteCooldownHours, 0, 168},
		{"connect_retries", v.ConnectRetries, 0, 3},
	}
	for _, c := range checks {
		if c.val < c.min || c.val > c.max {
			return fmt.Errorf("%s must be between %d and %d", c.name, c.min, c.max)
		}
	}
	if len(v.ConcurrencyPlans) > 100 {
		return fmt.Errorf("concurrency_plans has too many plans")
	}
	for id, n := range v.ConcurrencyPlans {
		if id == "" || len(id) > 64 {
			return fmt.Errorf("concurrency_plans has an invalid plan id")
		}
		if n < 1 || n > 64 {
			return fmt.Errorf("concurrency_plans.%s must be between 1 and 64", id)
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
	v.applyLegacy(s.relay.Plans())
	s.relay.SetPolicy(v.policy())
	return nil
}

func (s *Service) adminGetScheduling(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": schedulingFromPolicy(s.relay.Policy()),
		"defaults": schedulingSetting.defaults(),
		"plans":    planViews(s.relay.Plans(), s.relay.Accounts()),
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
