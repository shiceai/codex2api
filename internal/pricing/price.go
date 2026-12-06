// Package pricing 按官方 API 价格估算用量的费用（只显示，不扣费）：从厂商官方价格页同步单价，
// 管理端可手动设价覆盖；用量记录落库前按记录时的价格算好费用，没有价格的记录之后有了价格再补算。
package pricing

import "time"

// Rates 是一组单价：美元每百万 token，按百万分之一美元存整数（$0.075 存 75000）。
type Rates struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	// CacheRead 是命中缓存的输入 token 的单价；nil 表示没有单独的价格，按输入价算。
	CacheRead *int64 `json:"cache_read,omitempty"`
	// CacheWrite、CacheWrite1h 是写入缓存（5 分钟、1 小时）的输入 token 的单价；nil 表示没有单独的价格，
	// 按官方的倍数算：输入价的 1.25 倍、2 倍。
	CacheWrite   *int64 `json:"cache_write,omitempty"`
	CacheWrite1h *int64 `json:"cache_write_1h,omitempty"`
}

// cacheRates 返回实际用的缓存读取、5 分钟写入、1 小时写入单价（没有单独价格的按输入价和官方倍数补上）。
func (r Rates) cacheRates() (read, write, write1h int64) {
	read, write, write1h = r.Input, r.Input*5/4, r.Input*2
	if r.CacheRead != nil {
		read = *r.CacheRead
	}
	if r.CacheWrite != nil {
		write = *r.CacheWrite
	}
	if r.CacheWrite1h != nil {
		write1h = *r.CacheWrite1h
	}
	return read, write, write1h
}

// Tier 是按提示长度的分档：输入 token 总数（含命中缓存的部分）超过 Threshold 时，整次请求按这一档计价。
type Tier struct {
	Threshold int64 `json:"threshold"`
	Rates
}

// Promo 是限时价：End（Unix 毫秒）之前按这组单价计价，之后按标准价。各项都已填好，页面上没写限时价的项沿用标准价。
type Promo struct {
	End int64 `json:"end"`
	Rates
}

// Price 是一个模型的价格：标准单价，可选按提示长度分一档、限时价（两者不同时出现）。
type Price struct {
	Rates
	Tier  *Tier  `json:"tier,omitempty"`
	Promo *Promo `json:"promo,omitempty"`
}

// Usage 是一次请求计费用的 token 数，与用量记录一致。
type Usage struct {
	Prompt int64 // 输入总数，含命中缓存的部分
	Cached int64 // 命中缓存的输入
	// CacheWrite 是写入缓存的输入（含在 Prompt 里，和 Cached 不重叠），CacheWrite1h 是其中 1 小时档的部分。
	CacheWrite   int64
	CacheWrite1h int64
	Output       int64 // 回复，不含思考
	Thoughts     int64 // 思考，按输出价计（官方价格页写明输出价包含思考 token）
	// WebSearches 是联网搜索次数，按 WebSearchPrice 另算，不参与 Align。
	WebSearches int64
}

// WebSearchPrice 是联网搜索的官方价：每千次 10 美元，按百万分之一美元存（和 token 单价的存法相同，只是按千次计）。
// 一次的费用按十亿分之一美元算正好是这个数。各模型相同，不随价格同步变化。
const WebSearchPrice = 10_000_000

// Applied 是一次请求实际用的单价，以及是否用了分档价、限时价。
type Applied struct {
	Rates
	Tier  bool
	Promo bool
}

// At 返回在 at 时刻、提示长度为 prompt 的请求适用的单价。
func (p Price) At(prompt int64, at time.Time) Applied {
	switch {
	case p.Promo != nil && at.UnixMilli() < p.Promo.End:
		return Applied{Rates: p.Promo.Rates, Promo: true}
	case p.Tier != nil && prompt > p.Tier.Threshold:
		return Applied{Rates: p.Tier.Rates, Tier: true}
	}
	return Applied{Rates: p.Rates}
}

// Nanos 按单价算费用，单位十亿分之一美元，四舍五入。
// token 数 × 百万分之一美元每百万 token = 10⁻¹² 美元，除以 1000 得十亿分之一美元。
func (r Rates) Nanos(u Usage) int64 {
	return (r.units(u) + 500) / 1000
}

// units 是 token 数 × 单价之和（10⁻¹² 美元），Nanos 的未取整值。
func (r Rates) units(u Usage) int64 {
	cached := min(max(u.Cached, 0), u.Prompt)
	write := min(max(u.CacheWrite, 0), u.Prompt-cached)
	write1h := min(max(u.CacheWrite1h, 0), write)
	readRate, writeRate, write1hRate := r.cacheRates()
	return (u.Prompt-cached-write)*r.Input + cached*readRate + (write-write1h)*writeRate + write1h*write1hRate +
		(u.Output+u.Thoughts)*r.Output
}

// Align 调整输入的分配（普通输入、缓存读取、缓存写入；总量和输出不变），让按这组单价算出的费用尽量等于 targetNanos：
// 偏高时先把写入（先 1 小时档、再 5 分钟档）改成读取，再把普通输入改成读取；偏低时先把读取改成 5 分钟写入，
// 再把普通输入改成 5 分钟写入。有输入时普通输入至少留 1（客户端合并用量时零不覆盖非零）。
// full 为真表示对齐到了一个 token 的价差以内；到了极限仍差得多时为假，用量调到能到的极限。
func (r Rates) Align(u Usage, targetNanos int64) (out Usage, full bool) {
	readRate, writeRate, write1hRate := r.cacheRates()
	cached := min(max(u.Cached, 0), u.Prompt)
	write := min(max(u.CacheWrite, 0), u.Prompt-cached)
	write1h := min(max(u.CacheWrite1h, 0), write)
	write5m := write - write1h
	plain := u.Prompt - cached - write
	keep := int64(0) // 普通输入至少留的数
	if u.Prompt > 0 {
		keep = 1
	}
	if plain < keep {
		switch {
		case write5m > 0:
			write5m--
		case write1h > 0:
			write1h--
		default:
			cached--
		}
		plain++
	}
	split := func() Usage {
		v := u
		v.Cached, v.CacheWrite, v.CacheWrite1h = cached, write5m+write1h, write1h
		return v
	}
	need := targetNanos*1000 - r.units(split()) // 还要加（正）或减（负）的费用，10⁻¹² 美元
	step := int64(0)                            // 用到的最大单 token 价差，判断是否对齐
	// move 从 from 挪 n 个 token 到 to，每个 token 让费用变 delta；只朝 need 的方向挪，最多挪 limit 个。
	move := func(from, to *int64, limit, delta int64) {
		if need == 0 || delta == 0 || (need > 0) != (delta > 0) || limit <= 0 {
			return
		}
		n := min((abs(need)+abs(delta)/2)/abs(delta), limit)
		*from -= n
		*to += n
		need -= n * delta
		step = max(step, abs(delta))
	}
	if need < 0 {
		move(&write1h, &cached, write1h, readRate-write1hRate)
		move(&write5m, &cached, write5m, readRate-writeRate)
		move(&plain, &cached, plain-keep, readRate-r.Input)
	} else {
		move(&cached, &write5m, cached, writeRate-readRate)
		move(&plain, &write5m, plain-keep, writeRate-r.Input)
	}
	return split(), abs(need) <= max(step, 1000)
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// valid 报告单价是否可用：输入、输出价不为负且不全为 0，缓存价不为负。
func (r Rates) valid() bool {
	nonNegative := func(v *int64) bool { return v == nil || *v >= 0 }
	return r.Input >= 0 && r.Output >= 0 && r.Input+r.Output > 0 &&
		nonNegative(r.CacheRead) && nonNegative(r.CacheWrite) && nonNegative(r.CacheWrite1h)
}

// Valid 报告价格是否可用（手动设价时校验）。
func (p Price) Valid() bool {
	if !p.valid() {
		return false
	}
	if p.Tier != nil && (p.Tier.Threshold <= 0 || !p.Tier.valid()) {
		return false
	}
	if p.Promo != nil && (p.Promo.End <= 0 || !p.Promo.valid()) {
		return false
	}
	return p.Tier == nil || p.Promo == nil
}
