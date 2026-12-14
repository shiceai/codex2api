package relay

import (
	"context"
	"math"
	"time"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度预测：估一个账号一个周期（每周、每月）大概能跑多少 Token、值多少费用（同用量的费用口径）。只读，查询时算，
// 不刷新上游，不参与调度和计费。
//
// 依据账号级、窗口至少 7 天的额度窗口：本周期的额度读数（见 quotasample.go）和网关的用量配对，已用比例每涨 5 个
// 百分点以上记一个锚点，从倒数第四个锚点（最近三段）到当前读数，这段的用量 ÷ 已用比例涨了多少 = 每用掉 1% 对应
// 的用量；锚点不够、而账号整个周期都在号池里时，用本周期的累计用量 ÷ 已用比例。容量 = 每 1% 的用量 × 100。只配对
// 完成时间早于读数的请求（之后完成的还没算进读数）。
//
// 目标周期没有同长度的窗口时，用最短的那个窗口按天数折算（如每月按每周 × 30/7）。已用比例回落超过 1 个百分点
// （用了重置卡、换了套餐）时之前的锚点作废、本周期累计也不能用，重新积累。进度不足 5 个百分点不预测；不足 10 个
// 百分点或只有一段时标初步。

const (
	forecastBlock  = 0.05 // 一段至少涨这么多已用比例
	forecastBlocks = 3    // 取最近几段
	forecastJitter = 0.01 // 这以内的回落当抖动（取整、并发乱序）
	forecastFirm   = 0.10 // 进度不到这么多标初步
)

// 预测的周期。
const (
	ForecastWeek  = "week"
	ForecastMonth = "month"
)

// QuotaForecast 是一个周期的预测。
type QuotaForecast struct {
	// Period 是周期（ForecastWeek、ForecastMonth），Days 是周期的天数：有同长度的窗口时是窗口的天数。
	Period string
	Days   int
	// Extrapolated 表示没有同长度的窗口，按 Source 的窗口长度折算。
	Extrapolated bool
	// Source 是依据的额度窗口，账号没有可用的窗口时为 nil。
	Source *ForecastSource
	// Tokens 是预计整个周期的 Token，没法预测时为 0；CostNanos 是预计整个周期的费用（十亿分之一美元），配对的用量
	// 都没算出费用时为 nil，CostIncomplete 表示有一部分没算出费用（费用偏低）。
	Tokens         int64
	CostNanos      *int64
	CostIncomplete bool
	// Preliminary 表示样本少，只是初步估计。
	Preliminary bool
	// Reason 是没法预测的原因，能预测时为空。
	Reason string
}

// ForecastSource 是预测依据的额度窗口、当前读数的时间和本周期（账号加入之后）网关记下的用量。
type ForecastSource struct {
	Window     upstream.QuotaWindow
	ObservedAt time.Time
	Usage      store.UsageSum
}

// forecastBase 是一个窗口的配对结果：rate 是配对的用量，progress 是这段已用比例涨了多少，blocks 是段数（按本周期
// 累计算时为 0），reason 不为空时没法预测。
type forecastBase struct {
	source   ForecastSource
	rate     store.UsageSum
	progress float64
	blocks   int
	reason   string
}

// QuotaForecast 预测账号每周、每月的容量。a 是库里的账号；在号池里时用号池里的额度（含响应头带来的更新）。
func (r *Relay) QuotaForecast(ctx context.Context, a *store.Account, now time.Time) ([]QuotaForecast, error) {
	windows, inPool := upstream.UnmarshalQuota(a.QuotaJSON), false
	for _, p := range r.pool.Accounts() {
		if p.ID == a.ID {
			windows, inPool = p.Quota(), true
			break
		}
	}
	var cands []upstream.QuotaWindow
	for _, w := range windows {
		if sampleWindow(w) {
			cands = append(cands, w)
		}
	}
	bases := map[time.Duration]*forecastBase{}
	out := make([]QuotaForecast, 0, 2)
	for _, t := range []struct {
		period string
		days   int
		match  func(time.Duration) bool
	}{{ForecastWeek, 7, isWeek}, {ForecastMonth, 30, isMonth}} {
		f := QuotaForecast{Period: t.period, Days: t.days, Reason: "没有每周或更长的额度窗口"}
		if w, exact, ok := pickSource(cands, t.match); ok {
			b := bases[w.Period]
			if b == nil {
				var err error
				if b, err = r.forecastBase(ctx, a, w, inPool, now); err != nil {
					return nil, err
				}
				bases[w.Period] = b
			}
			f.fill(b, exact)
		}
		out = append(out, f)
	}
	return out, nil
}

// forecastBase 配对一个窗口本周期的读数和用量。
func (r *Relay) forecastBase(ctx context.Context, a *store.Account, w upstream.QuotaWindow, inPool bool, now time.Time) (*forecastBase, error) {
	seen := time.UnixMilli(a.QuotaRefreshedAt)
	if at, ok := r.samples.seenAt(a.ID, w.Period); ok && inPool {
		seen = at
	}
	start := w.Reset.Add(-w.Period)
	joined := time.UnixMilli(a.CreatedAt)
	from := start
	if joined.After(from) {
		from = joined
	}
	used := 1 - w.Remaining
	b := &forecastBase{source: ForecastSource{Window: w, ObservedAt: seen}}
	cycle, err := r.store.AccountUsageBetween(ctx, a.ID, from.UnixMilli(), now.UnixMilli()+1)
	if err != nil {
		return nil, err
	}
	b.source.Usage = cycle
	switch {
	case !w.Reset.After(now):
		b.reason = "额度窗口已到重置时间，刷新额度后再看"
		return b, nil
	case seen.Before(from): // 没查过额度时是 1970 年
		b.reason = "没有本周期的额度读数，刷新额度后再看"
		return b, nil
	}

	samples, err := r.store.QuotaSamples(ctx, a.ID, w.Period.Milliseconds(), from.UnixMilli(), seen.UnixMilli())
	if err != nil {
		return nil, err
	}
	points := make([]quotaPoint, 0, len(samples)+1)
	for _, s := range samples {
		if abs(s.ResetAt-w.Reset.UnixMilli()) <= sampleResetSlack.Milliseconds() { // 别的周期的不要
			points = append(points, quotaPoint{at: time.UnixMilli(s.ObservedAt), used: 1 - s.Remaining})
		}
	}
	points = append(points, quotaPoint{at: seen, used: used})
	base, blocks, broken, ok := pickBaseline(points)
	if ok && used-base.used >= forecastBlock-1e-9 {
		u, err := r.store.AccountUsageBetween(ctx, a.ID, base.at.UnixMilli(), seen.UnixMilli())
		if err != nil {
			return nil, err
		}
		if u.Requests > 0 {
			b.rate, b.progress, b.blocks = u, used-base.used, blocks
			return b, nil
		}
	}
	switch {
	case broken:
		b.reason = "额度回落过（如用了重置卡），再用掉 5% 后能预测"
	case joined.After(start):
		b.reason = "账号在本周期中途加入，再用掉 5% 后能预测"
	case used < forecastBlock-1e-9:
		b.reason = "已用不到 5%，暂时没法预测"
	default:
		u, err := r.store.AccountUsageBetween(ctx, a.ID, start.UnixMilli(), seen.UnixMilli())
		if err != nil {
			return nil, err
		}
		if u.Requests == 0 {
			b.reason = "本周期没有经过网关的用量"
			break
		}
		b.rate, b.progress = u, used
	}
	return b, nil
}

// fill 按窗口的配对结果填一个周期的预测；exact 为 false 时按窗口长度折算到周期的天数。
func (f *QuotaForecast) fill(b *forecastBase, exact bool) {
	src := b.source
	f.Source = &src
	f.Extrapolated = !exact
	period := src.Window.Period
	factor := 1.0
	if exact {
		f.Days = int(math.Round(period.Hours() / 24))
	} else {
		factor = float64(time.Duration(f.Days)*24*time.Hour) / float64(period)
	}
	f.Reason = b.reason
	if b.reason != "" {
		return
	}
	scale := factor / b.progress
	f.Tokens = int64(math.Round(float64(b.rate.Tokens) * scale))
	if b.rate.Priced() {
		c := int64(math.Round(float64(b.rate.CostNanos) * scale))
		f.CostNanos = &c
	}
	f.CostIncomplete = b.rate.Unpriced > 0
	f.Preliminary = b.progress < forecastFirm-1e-9 || (b.blocks > 0 && b.blocks < 2)
}

// pickSource 挑预测依据的窗口：同长度的优先，没有时用最短的（折算），exact 表示同长度。
func pickSource(cands []upstream.QuotaWindow, match func(time.Duration) bool) (w upstream.QuotaWindow, exact, ok bool) {
	for _, c := range cands {
		if match(c.Period) {
			return c, true, true
		}
	}
	for _, c := range cands {
		if !ok || c.Period < w.Period {
			w, ok = c, true
		}
	}
	return w, false, ok
}

func isWeek(d time.Duration) bool  { return abs(d-7*24*time.Hour) <= 12*time.Hour }
func isMonth(d time.Duration) bool { return d >= 28*24*time.Hour && d <= 31*24*time.Hour }

// quotaPoint 是一次读数：时间和已用比例。
type quotaPoint struct {
	at   time.Time
	used float64
}

// pickBaseline 在本周期的读数（按时间先后，最后一个是当前读数）里挑配对的起点：已用比例比上一个锚点涨了 5 个百分点
// 以上的记成锚点（第一个读数也是），起点是倒数第四个锚点（最近三段），blocks 是起点到最后一个锚点的段数。回落超过
// 1 个百分点时之前的锚点作废、broken 置位，1 个百分点以内的回落当抖动跳过。锚点不到两个时 ok 为 false。
func pickBaseline(points []quotaPoint) (base quotaPoint, blocks int, broken, ok bool) {
	var anchors []quotaPoint
	high := -1.0
	for _, p := range points {
		if p.used < high {
			if high-p.used <= forecastJitter+1e-9 {
				continue
			}
			broken = true
			anchors = anchors[:0]
		}
		high = p.used
		if len(anchors) == 0 || p.used-anchors[len(anchors)-1].used >= forecastBlock-1e-9 {
			anchors = append(anchors, p)
		}
	}
	if len(anchors) < 2 {
		return quotaPoint{}, 0, broken, false
	}
	i := max(len(anchors)-forecastBlocks-1, 0)
	return anchors[i], len(anchors) - 1 - i, broken, true
}
