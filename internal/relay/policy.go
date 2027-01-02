package relay

import (
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Policy 是管理端可调的调度与容错设置，整体替换、立即生效（见 Relay.SetPolicy）。
// 判断上游返回了什么、怎么守住账号安全的规则不在这里，写死在 decide 里。
type Policy struct {
	// Concurrency 是账号没单独设置时按套餐的并发上限：Plans 是改过的套餐（没改的用适配给的默认值，见
	// upstream.PlanLister），Other 是没列到的套餐（含还没查到套餐的）。账号可单独设置。
	Concurrency pool.Concurrency
	// SlotWait 是支持该模型的账号并发都满时，等名额的最长时间。
	SlotWait time.Duration
	// MaxAttempts 是单次请求最多尝试的次数，1 表示不换号。同号的重试不算在里面：请求没发到上游（见 ConnectRetries）、
	// 令牌被拒刷新后重发、上游暂时忙的退避重试（见 sameAccountWait）。
	MaxAttempts int
	// ConnectRetries 是请求没发到上游（连不上代理或上游、TLS 握手失败）时，在同一账号上最多重试几次（每次请求里每个账号
	// 分别计），0 表示不重试。上游没收到请求，重试不耗额度，只是多等。
	ConnectRetries int
	// CooldownWait 是单次请求最多等冷却的时间：选不到账号、而最早恢复的账号在剩余时间内就能用时，先等到那时再选一轮
	// （试过的账号也重新参与），不立即返回 429；0 表示不等。等待之后的尝试仍算在 MaxAttempts 里。
	CooldownWait time.Duration
	// RateLimitBase、RateLimitMax：瞬时限流（上游没给恢复时间）的冷却从 Base 起，
	// 同一账号连续触发就翻倍，最多 Max。
	RateLimitBase time.Duration
	RateLimitMax  time.Duration
	// RateLimitRetryDelay 是瞬时限流（上游没给恢复时间）后换下一个账号重试前的等待：不带恢复时间的 429
	// 往往是模型或项目级的，立刻换号只会在一秒内把每个号都打一遍。等一小段再试，避开这种连打。0 表示不等。
	RateLimitRetryDelay time.Duration
	// ServerErrorCooldown 是上游 5xx 后该账号这个模型的休息时间，0 表示不休息。
	ServerErrorCooldown time.Duration
	// QuotaRefresh 是后台刷新各账号额度的间隔，0 表示不刷新（只在同步时更新）。
	QuotaRefresh time.Duration
	// LowQuota 是避让阈值（0～1 的比例）：账号这个模型的剩余额度低于它时先选别的账号，0 表示不避让。
	LowQuota float64
	// StreamIdleTimeout 是流式响应中途两次从上游读到数据的最长间隔，超过就断开；0 表示不断开。
	StreamIdleTimeout time.Duration
	// Strategy 是选号方式（pool.Strategy*）：会话粘性的优先账号接不了或没有时怎么从能用的账号里选。
	// ResetFirst 是重置优先比较的窗口和容差，默认长周期、容差 0。
	Strategy   string
	ResetFirst pool.ResetFirst
	// RequireProxy 为 true 时只用绑定了代理的账号，没绑的不参与调度。
	RequireProxy bool
	// Sticky 是会话粘性的方式（StickyOff、StickyPreferred、StickyStrict）：同一对话优先用上次的账号；
	// StickyTTL 是对话闲置多久后不再粘。见 affinity.go。
	Sticky    string
	StickyTTL time.Duration
	// TOSPause 为 true 时，有账号被上游停用后整个号池暂停 TOSPauseWindow（见 poolpause.go），避免同一批账号
	// 接着被连带。默认关：没有证据表明暂停能避免连带，而暂停期间所有请求都会失败。关闭时 TOSPauseWindow 保留，供再次开启。
	TOSPause       bool
	TOSPauseWindow time.Duration
	// UpstreamWebSocket 为 true 时允许上游适配用 WebSocket 发生成请求（见 upstream.Request.WebSocket），默认开。
	// UpstreamWebSocketWait 是新对话最多等连接建好的时间（见 upstream.Request.WebSocketWait）。默认 2 秒：一般够新连接
	// 建好，连得慢时最多多等 2 秒再改走 HTTP。UpstreamWebSocketIdle 是每个账号最多留的空闲连接数（见
	// upstream.Request.WebSocketIdle）。默认 16：没有会话标识的一次性请求多时，每个都会留下一条只用过一次的连接。
	UpstreamWebSocket     bool
	UpstreamWebSocketWait time.Duration
	UpstreamWebSocketIdle int
	// KeyQueue 是 API Key 并发满了时每个 Key 最多排队的请求数，KeyQueueWait 是排队最多等多久；任一为 0 时不排队，
	// 并发满了立即拒绝（见 keylimit.go）。
	KeyQueue     int
	KeyQueueWait time.Duration
	// WindowOpen 是定时开窗（见 windowopen.go），默认关。
	WindowOpen WindowOpenSchedule
	// ResetCreditAuto 是自动使用额度重置卡（见 resetauto.go），默认关，账号可单独开关。
	ResetCreditAuto ResetCreditAuto
	// TimezoneRewrite 为 true 时，客户端在请求里上报的本机时区换成账号出口的时区（见 upstream.Request.Timezone）：
	// 绑定的代理的时区（手动指定的，没有时用测出的），直连或代理没有时用 TimezoneDefault（IANA 名），再没有就不改。
	// 默认开：出口在别处时，上游看到的 IP 和时区对得上。
	TimezoneRewrite bool
	TimezoneDefault string
	// StripWorkspaceGit 为 true 时去掉客户端上报的工作区 Git 信息（见 upstream.Request.StripWorkspaceGit）：一个账号给
	// 多人用时，上游从这里能看出背后是不同的人和仓库。默认关。
	StripWorkspaceGit bool
	// RepairReasoning 为 true 时去掉历史里上游认不出的推理条目（见 upstream.Request.RepairReasoning），对话不会因此卡住。
	// 默认开：这些条目对上游没有用，留着多半会让之后每一轮都被拒。
	RepairReasoning bool
	// RerouteCooldown 是上游把请求改派到别的模型（见 upstream.Call.ServedModel）后，这个账号的这个模型冷却多久；
	// 0 表示不冷却，只记录和告警。默认 24 小时：改派一般是账号被上游标记（如高风险网络活动），短时间内不会解除。
	RerouteCooldown time.Duration
}

// DefaultPolicy 是未配置时的设置。5xx 休息时间按小号池取得较短：一两个号的池子不能因为一次 500
// 整体停很久。等冷却默认 30 秒：容量不足（10 秒）、5xx 休息（30 秒）这类短冷却等得到，瞬时限流（60 秒起）和额度耗尽不等。
// 流式空闲 300 秒：上游可能把工具调用里很长的参数生成完才一起发，模型写大文件时几分钟没有数据（按 33 token/秒算，
// 写 4,000 token 以上就超过 2 分钟）；300 秒约够写 1 万 token。
func DefaultPolicy() Policy {
	return Policy{
		Concurrency:           pool.Concurrency{Other: pool.DefaultOtherConcurrency},
		SlotWait:              30 * time.Second,
		MaxAttempts:           3,
		ConnectRetries:        1,
		CooldownWait:          30 * time.Second,
		RateLimitBase:         60 * time.Second,
		RateLimitMax:          300 * time.Second,
		RateLimitRetryDelay:   800 * time.Millisecond,
		ServerErrorCooldown:   30 * time.Second,
		QuotaRefresh:          15 * time.Minute,
		LowQuota:              0.1,
		StreamIdleTimeout:     300 * time.Second,
		Strategy:              pool.StrategyRoundRobin,
		ResetFirst:            pool.ResetFirst{Window: pool.ResetWindowLong},
		Sticky:                StickyStrict,
		StickyTTL:             time.Hour,
		TOSPauseWindow:        6 * time.Hour,
		UpstreamWebSocket:     true,
		UpstreamWebSocketWait: 2 * time.Second,
		UpstreamWebSocketIdle: 16,
		KeyQueue:              10,
		KeyQueueWait:          30 * time.Second,
		TimezoneRewrite:       true,
		RepairReasoning:       true,
		ResetCreditAuto:       ResetCreditAuto{Lead: time.Hour},
		RerouteCooldown:       24 * time.Hour,
	}
}

// requestTimezone 是发给上游的请求里客户端时区要换成的值（见 Policy.TimezoneRewrite），空表示不改。
func requestTimezone(p Policy, a *store.Account) string {
	if !p.TimezoneRewrite {
		return ""
	}
	if a.ProxyTimezone != "" {
		return a.ProxyTimezone
	}
	return p.TimezoneDefault
}

// SetPolicy 替换调度与容错设置，立即生效。号池持有的部分在同一把锁里下发，并发修改时它和快照里的策略一致。
func (r *Relay) SetPolicy(p Policy) {
	r.updateConfig(func(c *runtimeConfig) {
		c.policy = p
		r.pool.SetDefaultConcurrency(pool.PlanConcurrency(r.plans, p.Concurrency))
		r.pool.SetLowQuota(p.LowQuota)
		r.pool.SetRequireProxy(p.RequireProxy)
		r.pool.SetStrategy(p.Strategy)
		r.pool.SetResetFirst(p.ResetFirst)
	})
}

// Plans 返回上游适配列出的套餐（见 upstream.PlanLister），没列时为 nil。
func (r *Relay) Plans() []upstream.Plan {
	return r.plans
}

// ConcurrencyDefaults 返回生效的按套餐的默认并发上限（适配的默认值叠上改过的）。
func (r *Relay) ConcurrencyDefaults() pool.Concurrency {
	return pool.PlanConcurrency(r.plans, r.Policy().Concurrency)
}

// ConcurrencyLimit 返回号池里某账号当前生效的并发上限；账号不在号池里（停用、不存在）时返回 0。
func (r *Relay) ConcurrencyLimit(accountID int64) int {
	for _, a := range r.pool.Accounts() {
		if a.ID == accountID {
			return r.pool.Limit(a)
		}
	}
	return 0
}

// Policy 返回当前的调度与容错设置。
func (r *Relay) Policy() Policy {
	return r.config().policy
}
