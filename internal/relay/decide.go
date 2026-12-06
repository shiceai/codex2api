package relay

import (
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

const (
	// capacityCooldown：模型全局容量不足，换号多半也没用，只短暂退避。
	capacityCooldown = 10 * time.Second
	// quotaCooldown：额度耗尽、上游和额度快照都没给恢复时间时的冷却；后台刷新额度发现恢复了会提前解除。
	quotaCooldown = time.Hour
	// maxResetCooldown 是按恢复时间冷却的上限，防止给出离谱的时间。额度窗口最长按月算，约 31 天。
	maxResetCooldown = 32 * 24 * time.Hour
)

// 自动停用账号时记下的原因，管理端账号页显示。
const (
	ReasonSuspended    = "账号被上游停用（suspended）"
	ReasonUnauthorized = "凭据无效或已失效"
)

// action 是对一次上游失败的处理方式。
type action int

const (
	actionRetry  action = iota // 换号重试
	actionReturn               // 不再换号，按分类返回给客户端
)

func (a action) String() string {
	if a == actionReturn {
		return "return"
	}
	return "retry"
}

// decision 是对一次上游非 2xx 响应的处理决定。
type decision struct {
	action action
	// cooldown > 0 时让该账号的这个模型冷却这么久。
	cooldown time.Duration
	// backoff 为真表示瞬时限流：冷却时长按该账号的连续次数算（见 rateLimitBackoff），cooldown 为 0。
	backoff bool
	// disable 非空时停用账号，值为停用原因。
	disable string
}

// decide 把上游失败的分类换成下一步动作。纯函数，不读写任何状态。
//
// 适配给了处理建议（上游特有的失败）时照建议做。账号被封：停用账号、不换号（被封的原因可能和请求有关）。
// 凭据无效：停用账号，换号重试。其它 403 一律不在本次请求里换号：如果是请求内容触发的，换号可能连累其他账号。
// 额度耗尽、限流按上游给的恢复时间冷却，没给时额度耗尽冷却到额度窗口重置（见 applyDecision），
// 限流按连续次数退避；容量不足短暂冷却后换号。
func decide(e upstream.Failure, p Policy, now time.Time) decision {
	if a := e.Advice; a != nil {
		d := decision{action: actionReturn, cooldown: a.Cooldown, disable: a.Disable}
		if a.Retry {
			d.action = actionRetry
		}
		return d
	}
	switch e.Kind {
	case upstream.KindTOSViolation:
		return decision{action: actionReturn, disable: ReasonSuspended}
	case upstream.KindUnauthorized:
		return decision{action: actionRetry, disable: ReasonUnauthorized}
	case upstream.KindForbidden:
		return decision{action: actionReturn}
	case upstream.KindQuotaExhausted:
		if !e.ResetAt.IsZero() {
			return decision{action: actionRetry, cooldown: untilReset(e.ResetAt, now)}
		}
		return decision{action: actionRetry, cooldown: quotaCooldown}
	case upstream.KindRateLimit:
		if !e.ResetAt.IsZero() {
			return decision{action: actionRetry, cooldown: untilReset(e.ResetAt, now)}
		}
		return decision{action: actionRetry, backoff: true}
	case upstream.KindModelCapacity:
		if !e.ResetAt.IsZero() {
			return decision{action: actionRetry, cooldown: untilReset(e.ResetAt, now)}
		}
		return decision{action: actionRetry, cooldown: capacityCooldown}
	case upstream.KindServerError:
		return decision{action: actionRetry, cooldown: p.ServerErrorCooldown}
	default: // 请求本身的问题，换号也一样
		return decision{action: actionReturn}
	}
}

// untilReset 返回到上游恢复时间的时长，限制在 [1 秒, maxResetCooldown]。
func untilReset(at, now time.Time) time.Duration {
	d := at.Sub(now)
	if d < time.Second {
		return time.Second
	}
	if d > maxResetCooldown {
		return maxResetCooldown
	}
	return d
}

// rateLimitBackoff 返回连续第 n 次瞬时限流的冷却：RateLimitBase × 2^(n-1)，不超过 RateLimitMax。
func rateLimitBackoff(n int, p Policy) time.Duration {
	d := p.RateLimitBase
	for i := 1; i < n && d < p.RateLimitMax; i++ {
		d *= 2
	}
	return min(d, p.RateLimitMax)
}
