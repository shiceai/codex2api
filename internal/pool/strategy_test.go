package pool

import (
	"math"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

// setReset 把账号的剩余额度比例和重置时间写进额度快照，然后重新加载。
func (f *fixture) setReset(id int64, _ string, remaining float64, reset time.Time) {
	f.t.Helper()
	f.setQuota(id, upstream.TierPro, remaining, reset)
}

// 失败率按 alpha 计入，不再有结果时每 15 分钟减半；首字延迟取平滑值。
func TestHealthDecay(t *testing.T) {
	now := time.Now()
	h := &health{}
	h.note(true, 0, now)
	if math.Abs(h.failureAt(now)-healthAlpha) > 1e-9 {
		t.Fatalf("一次失败后应为 %v：%v", healthAlpha, h.failureAt(now))
	}
	if got := h.failureAt(now.Add(healthHalfLife)); math.Abs(got-healthAlpha/2) > 1e-9 {
		t.Fatalf("15 分钟后应减半：%v", got)
	}
	h.note(false, 2*time.Second, now)
	h.note(false, 4*time.Second, now)
	if want := 0.2*4000 + 0.8*2000; math.Abs(h.latencyMs-want) > 1e-6 {
		t.Fatalf("首字延迟平滑值应为 %v：%v", want, h.latencyMs)
	}
}

// 智能：近期失败多、额度少、延迟高、负载高的账号分数低，少选；分数接近的轮流。
func TestSmartStrategy(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-haiku-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-haiku-4.5")
	f.reload()
	f.pool.SetStrategy(StrategySmart)

	if got := f.selectIDs("claude-haiku-4.5", 4); got[a] != 2 || got[b] != 2 {
		t.Fatalf("分数相同应轮流：%v", got)
	}
	for range 3 {
		f.pool.NoteFailure(a)
	}
	if got := f.selectIDs("claude-haiku-4.5", 4); got[b] != 4 {
		t.Fatalf("近期失败多的 a 应少选：%v", got)
	}

	g := newFixture(t)
	c := g.addAccount("c@example.com", "enabled", "claude-haiku-4.5")
	d := g.addAccount("d@example.com", "enabled", "claude-haiku-4.5")
	g.setLeft(c, 0.2)
	g.setLeft(d, 0.9)
	g.pool.SetStrategy(StrategySmart)
	if got := g.selectIDs("claude-haiku-4.5", 4); got[d] != 4 {
		t.Fatalf("额度多的 d 应优先：%v", got)
	}
	// d 的首字延迟 60 秒：延迟分 0.14，比 c 低 0.43，盖过额度的差（0.56）还差一点，仍选 d；再加上负载就轮到 c。
	g.pool.NoteSuccess(d, 60*time.Second)
	if got := g.selectIDs("claude-haiku-4.5", 2); got[d] != 2 {
		t.Fatalf("额度差更大时仍选 d：%v", got)
	}
	g.pool.SetDefaultConcurrency(UniformConcurrency(2))
	held, err := g.pool.Select(nil, "claude-haiku-4.5", map[int64]bool{c: true}, 0)
	if err != nil || held.Account.ID != d {
		t.Fatalf("应占住 d：%v %v", held, err)
	}
	if id, _, err := g.pick("claude-haiku-4.5"); err != nil || id != c {
		t.Fatalf("d 一半名额被占、延迟又高时应选 c：%d %v", id, err)
	}
	held.Release()
}

// 重置优先：先用额度最早重置的账号；没用过的窗口（剩 100%）排在后面；同时重置的选负载低的；都不知道时轮流。
func TestResetFirstStrategy(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-haiku-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-haiku-4.5")
	c := f.addAccount("c@example.com", "enabled", "claude-haiku-4.5")
	now := time.Now()
	f.setReset(a, "claude-haiku-4.5", 0.5, now.Add(3*time.Hour))
	f.setReset(b, "claude-haiku-4.5", 0.7, now.Add(time.Hour))
	f.setReset(c, "claude-haiku-4.5", 1, now.Add(30*time.Minute)) // 没用过：重置时间不算
	f.pool.SetStrategy(StrategyResetFirst)

	if got := f.selectIDs("claude-haiku-4.5", 3); got[b] != 3 {
		t.Fatalf("应一直选最早重置的 b：%v", got)
	}
	// b 并发满了：选下一个重置的 a，而不是没用过的 c。
	f.pool.SetDefaultConcurrency(UniformConcurrency(1))
	held, err := f.pool.Select(nil, "claude-haiku-4.5", nil, 0)
	if err != nil || held.Account.ID != b {
		t.Fatalf("应先选 b：%v %v", held, err)
	}
	if id, _, err := f.pick("claude-haiku-4.5"); err != nil || id != a {
		t.Fatalf("b 满了应选 a：%d %v", id, err)
	}
	held.Release()

	// a、b 在同一分钟内重置：选负载低的。
	f.setReset(a, "claude-haiku-4.5", 0.5, now.Add(time.Hour+20*time.Second))
	f.pool.SetDefaultConcurrency(UniformConcurrency(4))
	held, err = f.pool.Select(nil, "claude-haiku-4.5", map[int64]bool{a: true, c: true}, 0)
	if err != nil || held.Account.ID != b {
		t.Fatalf("应占住 b：%v %v", held, err)
	}
	if id, _, err := f.pick("claude-haiku-4.5"); err != nil || id != a {
		t.Fatalf("同时重置时应选负载低的 a：%d %v", id, err)
	}
	held.Release()

	// 都不知道重置时间（都没用过）：轮流。
	g := newFixture(t)
	x := g.addAccount("x@example.com", "enabled", "claude-haiku-4.5")
	y := g.addAccount("y@example.com", "enabled", "claude-haiku-4.5")
	g.reload()
	g.pool.SetStrategy(StrategyResetFirst)
	if got := g.selectIDs("claude-haiku-4.5", 4); got[x] != 2 || got[y] != 2 {
		t.Fatalf("都不知道重置时间时应轮流：%v", got)
	}
}

// 重置优先按窗口长度比较：默认长周期（每周），可选短周期（5 小时）；只认用过、没到重置时间的窗口。
func TestResetFirstWindow(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m")
	b := f.addAccount("b@example.com", "enabled", "m")
	now := time.Now()
	week := 7 * 24 * time.Hour
	window := func(name string, period time.Duration, left float64, reset time.Duration) upstream.QuotaWindow {
		return upstream.QuotaWindow{Name: name, Remaining: left, Reset: now.Add(reset), Period: period}
	}
	// A 的 5 小时窗口剩得最少、2 小时后重置；B 的每周额度明天重置、还剩 40%。
	f.setWindows(a, upstream.TierPro, window("5 小时", 5*time.Hour, 0.2, 2*time.Hour), window("每周", week, 0.7, 6*24*time.Hour))
	f.setWindows(b, upstream.TierPro, window("5 小时", 5*time.Hour, 0.9, 4*time.Hour), window("每周", week, 0.4, 24*time.Hour))
	f.pool.SetStrategy(StrategyResetFirst)

	if got := f.selectIDs("m", 3); got[b] != 3 {
		t.Fatalf("默认按长周期，应选每周额度先重置的 b：%v", got)
	}
	f.pool.SetResetFirst(ResetFirst{Window: ResetWindowShort})
	if got := f.selectIDs("m", 3); got[a] != 3 {
		t.Fatalf("按短周期应选 5 小时额度先重置的 a：%v", got)
	}
	// B 的每周窗口没用过：不拿 5 小时窗口凑，排在后面。
	f.setWindows(b, upstream.TierPro, window("5 小时", 5*time.Hour, 0.9, 4*time.Hour), window("每周", week, 1, 24*time.Hour))
	f.pool.SetResetFirst(ResetFirst{Window: ResetWindowLong})
	if got := f.selectIDs("m", 3); got[a] != 3 {
		t.Fatalf("b 的每周额度没用过，应选 a：%v", got)
	}
}

// 容差：最早重置之后容差以内的账号一起分流，剩余多、负载低的先用，分数接近的轮流；容差 0 时只用最早的。
func TestResetFirstTolerance(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m")
	b := f.addAccount("b@example.com", "enabled", "m")
	c := f.addAccount("c@example.com", "enabled", "m")
	now := time.Now()
	week := 7 * 24 * time.Hour
	set := func(id int64, left float64, reset time.Duration) {
		f.setWindows(id, upstream.TierPro, upstream.QuotaWindow{Name: "每周", Remaining: left, Reset: now.Add(reset), Period: week})
	}
	set(a, 0.3, 10*time.Hour)
	set(b, 0.6, 10*time.Hour+17*time.Minute)
	set(c, 0.9, 10*time.Hour+40*time.Minute) // 在 a 之后 40 分钟，容差 30 分钟时不入组
	f.pool.SetStrategy(StrategyResetFirst)

	if got := f.selectIDs("m", 3); got[a] != 3 {
		t.Fatalf("容差 0 时应只用最早重置的 a：%v", got)
	}
	f.pool.SetResetFirst(ResetFirst{Window: ResetWindowLong, Tolerance: 30 * time.Minute})
	if got := f.selectIDs("m", 3); got[b] != 3 {
		t.Fatalf("组内应先用剩余多的 b：%v", got)
	}
	set(a, 0.58, 10*time.Hour)
	if got := f.selectIDs("m", 4); got[a] != 2 || got[b] != 2 || got[c] != 0 {
		t.Fatalf("分数接近时组内轮流、组外的 c 不选：%v", got)
	}
}
