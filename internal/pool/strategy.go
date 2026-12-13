package pool

import (
	"math"
	"sort"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 选号方式：会话粘性的优先账号接不了或没有时，从能用的账号（已排除冷却、并发已满、额度避让的）里怎么选。
const (
	StrategyRoundRobin = "round_robin" // 轮询：按顺序轮流
	StrategySmart      = "smart"       // 智能：按负载、剩余额度、近期失败率、首字延迟打分，分数接近的轮流
	StrategyResetFirst = "reset_first" // 重置优先：先用额度最快重置的账号
)

// 重置优先比较哪个额度窗口（按窗口长度分，不认名字）：账号这个模型适用的窗口里周期最长或最短的，同样长的取剩余最少的。
const (
	// ResetWindowLong 是长周期（如每周、每月）：重置时没用完的额度会浪费掉，默认按它。
	ResetWindowLong = "long"
	// ResetWindowShort 是短周期（如 5 小时）。
	ResetWindowShort = "short"
)

// ResetFirst 是重置优先的设置：Window 是比较的窗口（ResetWindow*，不认识的按长周期）；Tolerance 是容差，
// 0 时重置时间相差 resetTie 以内的算同时、选负载最低的，大于 0 时最早重置之后 Tolerance 以内的账号一起分流
// （见 resetFirstLocked）。
type ResetFirst struct {
	Window    string
	Tolerance time.Duration
}

// 智能选号的系数和容差（固定不开放）：分数 = 负载×1 + 剩余额度×0.8 + 健康×1 + 延迟×0.5，
// 和最高分差在 smartTolerance 以内的账号轮流选，免得分数稍高的一个账号接下所有请求。
const (
	smartLoadWeight    = 1.0
	smartQuotaWeight   = 0.8
	smartHealthWeight  = 1.0
	smartLatencyWeight = 0.5
	smartTolerance     = 0.05
	// latencyHalfScore：首字延迟为它时延迟分是 0.5。
	latencyHalfScore = 10 * time.Second
	// unknownQuotaScore：没有额度信息的账号按剩一半算。
	unknownQuotaScore = 0.5
)

// 近期失败率的平滑：每次结果按 healthAlpha 计入，不再有结果时按 healthHalfLife 衰减，失败过的账号一段时间后恢复。
const (
	healthAlpha    = 0.2
	healthHalfLife = 15 * time.Minute
)

// resetTie：重置时间相差在这以内的按同时重置算，再比负载。
const resetTie = time.Minute

// SetStrategy 设置选号方式（Strategy*），不认识的按轮询。
func (p *Pool) SetStrategy(s string) {
	p.strategy.Store(s)
}

// SetResetFirst 设置重置优先比较的窗口和容差。
func (p *Pool) SetResetFirst(c ResetFirst) {
	p.resetFirst.Store(c)
}

func (p *Pool) strategyName() string {
	s, _ := p.strategy.Load().(string)
	return s
}

// health 是账号近期的失败率（0～1，随时间衰减）和流式首字延迟（指数平滑）。只在内存里，重启后清零。
type health struct {
	failure   float64
	updated   time.Time
	latencyMs float64   // 0 表示还没有样本
	okAt      time.Time // 最近一次成功的时间
}

// failureAt 返回 now 时衰减后的失败率。
func (h *health) failureAt(now time.Time) float64 {
	if h.updated.IsZero() || !now.After(h.updated) {
		return h.failure
	}
	return h.failure * math.Pow(0.5, now.Sub(h.updated).Seconds()/healthHalfLife.Seconds())
}

// note 计入一次结果：failed 为失败；firstByte 大于 0 时计入首字延迟。
func (h *health) note(failed bool, firstByte time.Duration, now time.Time) {
	sample := 0.0
	if failed {
		sample = 1
	}
	h.failure = healthAlpha*sample + (1-healthAlpha)*h.failureAt(now)
	h.updated = now
	if !failed {
		h.okAt = now
	}
	if ms := float64(firstByte.Milliseconds()); ms > 0 {
		if h.latencyMs == 0 {
			h.latencyMs = ms
		} else {
			h.latencyMs = healthAlpha*ms + (1-healthAlpha)*h.latencyMs
		}
	}
}

// healthLocked 返回账号的统计，没有时新建。调用方持有 p.mu。
func (p *Pool) healthLocked(accountID int64) *health {
	h := p.health[accountID]
	if h == nil {
		h = &health{}
		p.health[accountID] = h
	}
	return h
}

// LastSuccess 返回账号最近一次请求成功的时间（只在本进程内记，重启后从头记），没有时为零值。
func (p *Pool) LastSuccess(accountID int64) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.health[accountID]; h != nil {
		return h.okAt
	}
	return time.Time{}
}

// NoteFailure 记一次和账号有关的失败（连不上上游或代理、5xx、瞬时限流、流式第一帧前断开），计入近期失败率。
// 请求本身的问题、额度耗尽、全局容量不足不算：前者不是账号的问题，后两者有冷却和额度处理。
func (p *Pool) NoteFailure(accountID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.healthLocked(accountID).note(true, 0, time.Now())
}

// chooseLocked 按选号方式从 candidates（非空）里选一个。调用方持有 p.mu。
func (p *Pool) chooseLocked(candidates []candidate, now time.Time) candidate {
	switch p.strategyName() {
	case StrategySmart:
		return p.smartLocked(candidates, now)
	case StrategyResetFirst:
		return p.resetFirstLocked(candidates, now)
	}
	return p.rotate(candidates)
}

// rotate 按全局游标轮流选，每次推进游标。
func (p *Pool) rotate(candidates []candidate) candidate {
	return candidates[(p.cursor.Add(1)-1)%uint64(len(candidates))]
}

// load 返回账号占用的并发比例（0～1）。调用方持有 p.mu。
func (p *Pool) load(a *Account) float64 {
	limit := p.Limit(a)
	if limit <= 0 {
		return 0
	}
	return min(float64(p.inflight[a.ID])/float64(limit), 1)
}

// smartScore 是智能选号的分数，越高越好。调用方持有 p.mu。
func (p *Pool) smartScore(c candidate, now time.Time) float64 {
	quota := unknownQuotaScore
	if rem, ok := c.account.QuotaLeft(c.model); ok {
		quota = min(max(rem, 0), 1)
	}
	healthy, latency := 1.0, 1.0
	if h := p.health[c.account.ID]; h != nil {
		healthy = 1 - min(h.failureAt(now), 1)
		if h.latencyMs > 0 {
			half := float64(latencyHalfScore.Milliseconds())
			latency = half / (half + h.latencyMs)
		}
	}
	return smartLoadWeight*(1-p.load(c.account)) + smartQuotaWeight*quota + smartHealthWeight*healthy + smartLatencyWeight*latency
}

// smartLocked 按智能选号的分数选（见 pickTop）。调用方持有 p.mu。
func (p *Pool) smartLocked(candidates []candidate, now time.Time) candidate {
	scores := make([]float64, len(candidates))
	for i, c := range candidates {
		scores[i] = p.smartScore(c, now)
	}
	return p.pickTop(candidates, scores)
}

// pickTop 选分数最高的，和最高分差在 smartTolerance 以内的按账号 ID 排好后轮流选。调用方持有 p.mu。
func (p *Pool) pickTop(candidates []candidate, scores []float64) candidate {
	best := math.Inf(-1)
	for _, s := range scores {
		best = max(best, s)
	}
	top := make([]candidate, 0, len(candidates))
	for i, c := range candidates {
		if best-scores[i] <= smartTolerance {
			top = append(top, c)
		}
	}
	sort.Slice(top, func(i, j int) bool { return top[i].account.ID < top[j].account.ID })
	return p.rotate(top)
}

// resetWindow 返回账号这个模型要比较的额度窗口：适用的窗口里周期最长（short 为 true 时最短）的，同样长的取剩余最少的。
// 只认用过（剩余不到 100%）、重置时间还没到的，不换别的窗口凑：没用过的窗口开始用了才计时，这样的账号排在后面，
// 先把已经开始用的额度用完。
func resetWindow(a *Account, model string, short bool, now time.Time) (upstream.QuotaWindow, bool) {
	var w upstream.QuotaWindow
	found := false
	for _, x := range a.quota {
		if !x.Applies(model) {
			continue
		}
		if !found || (short && x.Period < w.Period) || (!short && x.Period > w.Period) ||
			(x.Period == w.Period && x.Remaining < w.Remaining) {
			w, found = x, true
		}
	}
	if !found || w.Remaining >= 1 || !w.Reset.After(now) {
		return upstream.QuotaWindow{}, false
	}
	return w, true
}

// resetFirstLocked 选要比较的窗口（见 resetWindow）最早重置的账号。容差为 0 时相差 resetTie 以内的算同时，
// 同时重置的选负载最低的，再相同的轮流；容差大于 0 时最早重置之后容差以内的一起分流：按空闲并发比例加 0.8 倍的
// 这个窗口的剩余比例打分（见 pickTop）。都不知道重置时间时所有账号算一组。调用方持有 p.mu。
func (p *Pool) resetFirstLocked(candidates []candidate, now time.Time) candidate {
	cfg, _ := p.resetFirst.Load().(ResetFirst)
	short := cfg.Window == ResetWindowShort
	var earliest time.Time
	windows := make([]upstream.QuotaWindow, len(candidates))
	known := make([]bool, len(candidates))
	for i, c := range candidates {
		windows[i], known[i] = resetWindow(c.account, c.model, short, now)
		if known[i] && (earliest.IsZero() || windows[i].Reset.Before(earliest)) {
			earliest = windows[i].Reset
		}
	}
	tie := resetTie
	if cfg.Tolerance > 0 {
		tie = cfg.Tolerance
	}
	group := make([]candidate, 0, len(candidates))
	var scores []float64
	for i, c := range candidates {
		if !earliest.IsZero() && (!known[i] || windows[i].Reset.Sub(earliest) > tie) {
			continue
		}
		group = append(group, c)
		if cfg.Tolerance > 0 {
			rem := unknownQuotaScore
			if known[i] {
				rem = windows[i].Remaining
			} else if left, ok := c.account.QuotaLeft(c.model); ok {
				rem = min(max(left, 0), 1)
			}
			scores = append(scores, 1-p.load(c.account)+smartQuotaWeight*rem)
		}
	}
	if cfg.Tolerance > 0 {
		return p.pickTop(group, scores)
	}
	lowest := math.Inf(1)
	for _, c := range group {
		lowest = min(lowest, p.load(c.account))
	}
	least := group[:0:0]
	for _, c := range group {
		if p.load(c.account) == lowest {
			least = append(least, c)
		}
	}
	sort.Slice(least, func(i, j int) bool { return least[i].account.ID < least[j].account.ID })
	return p.rotate(least)
}
