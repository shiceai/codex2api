package relay

import (
	"math"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/pricing"
)

// 缓存读写按 credit 对齐（设置 → 价格 → 用量口径，默认关）：开着时，上游没报 token 用量的请求在拿到 credit 后，
// 调整缓存读写的分配（总输入、输出不变；起点是提示缓存的模拟值，没模拟时是全部普通输入），让按官方价算的费用
// × 对齐倍率 = credit × credit 单价。下游按对齐倍率计费时，每条请求的下游计费正好等于 credit 折算。
// 调整后的数回给客户端、记进用量；对齐时的倍率和单价、对齐前的模拟值、是否调到了极限记进用量详情。
// 只调整下游 Key 的请求，没有这个模型的价格、上游没给 credit 的不调整。

// creditAlignment 是对齐用的设置：Rate 是对齐倍率（下游按官方价的多少倍收费），Price 是 credit 单价（美元）。
type creditAlignment struct {
	Rate, Price float64
}

// SetCreditAlign 设置对齐倍率和 credit 单价，任一不大于 0 时不对齐。立即生效。
func (r *Relay) SetCreditAlign(rate, price float64) {
	if rate <= 0 || price <= 0 {
		r.alignment.Store(nil)
		return
	}
	r.alignment.Store(&creditAlignment{Rate: rate, Price: price})
}

// alignState 是一次请求的对齐结果，在拼出最终用量时填（和记用量在同一个协程里先后发生）。
type alignState struct {
	cfg               creditAlignment // 这次请求用的对齐倍率和单价
	done              bool
	simRead, simWrite int64 // 对齐前的缓存读取、写入
	full              bool  // 对齐到了目标；为假时只调到了极限
}

// alignFor 给请求设上按 credit 对齐的调整，返回记结果用的状态；不对齐时返回 nil。model 是发给上游的模型 ID。
func (r *Relay) alignFor(req Request, model string) *alignState {
	cfg := r.alignment.Load()
	if cfg == nil || r.prices == nil || req.APIKeyID <= 0 || req.built == nil {
		return nil
	}
	st := &alignState{cfg: *cfg}
	ratio := cfg.Price / cfg.Rate // 每个 credit 对应的官方价费用（美元）
	req.built.SetUsageAdjust(func(u *kiro.Usage) {
		if u.Credits <= 0 {
			return
		}
		total := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
		in := pricing.Usage{Prompt: total, Cached: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens,
			CacheWrite1h: u.CacheWrite1hTokens, Output: u.OutputTokens}
		out, full, ok := r.prices.Align(model, time.Now(), in, int64(math.Round(u.Credits*ratio*1e9)))
		if !ok {
			return
		}
		st.done, st.simRead, st.simWrite, st.full = true, u.CacheReadTokens, u.CacheWriteTokens, full
		u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = out.Cached, out.CacheWrite, out.CacheWrite1h
		u.InputTokens = total - out.Cached - out.CacheWrite
		u.CacheSimulated = true
	})
	return st
}
