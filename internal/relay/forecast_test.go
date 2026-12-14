package relay

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

const (
	day  = 24 * time.Hour
	week = 7 * day
)

// forecastEnv 是额度预测的测试环境：账号 a 在号池里，加入时间可设，now 是预测时的"现在"。
type forecastEnv struct {
	*env
	id  int64
	acc *store.Account
	now time.Time
	seq int
}

func newForecastEnv(t *testing.T, now, joined time.Time) *forecastEnv {
	t.Helper()
	e := newEnv(t, "a")
	id := e.ids["a"]
	a, err := e.store.GetAccount(context.Background(), e.enc, id)
	if err != nil {
		t.Fatal(err)
	}
	a.CreatedAt = joined.UnixMilli()
	return &forecastEnv{env: e, id: id, acc: a, now: now}
}

func window(name string, remaining float64, reset time.Time, period time.Duration) upstream.QuotaWindow {
	return upstream.QuotaWindow{Name: name, Remaining: remaining, Reset: reset, Period: period}
}

// reading 在 at 时看到额度：换进号池、记读数（同响应头带来额度时）。
func (f *forecastEnv) reading(at time.Time, windows ...upstream.QuotaWindow) {
	f.t.Helper()
	f.relay.pool.SetQuota(f.id, windows)
	f.relay.noteQuotaSamples(context.Background(), f.id, windows, at, false)
	f.acc.QuotaRefreshedAt = at.UnixMilli()
}

// usage 记一条在 at 完成的用量；cost 为负时没算出费用。
func (f *forecastEnv) usage(at time.Time, tokens, cost int64) {
	f.t.Helper()
	f.seq++
	rec := &store.UsageRecord{RequestID: "r" + strconv.Itoa(f.seq), AccountID: f.id, StatusCode: 200,
		TotalTokens: tokens, CreatedAt: at.UnixMilli()}
	if cost >= 0 {
		rec.CostNanos = &cost
	}
	if err := f.store.InsertUsage(context.Background(), rec); err != nil {
		f.t.Fatal(err)
	}
}

func (f *forecastEnv) forecast() (weekly, monthly QuotaForecast) {
	f.t.Helper()
	got, err := f.relay.QuotaForecast(context.Background(), f.acc, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(got) != 2 || got[0].Period != ForecastWeek || got[1].Period != ForecastMonth {
		f.t.Fatalf("forecasts = %+v", got)
	}
	return got[0], got[1]
}

// 中途加入的账号：读数每涨 5 个百分点一段，取最近三段配对用量；每月按每周折算。
func TestForecastIncremental(t *testing.T) {
	now := time.Now()
	reset := now.Add(2 * day)
	start := reset.Add(-week)
	f := newForecastEnv(t, now, start.Add(day))
	f.usage(start.Add(day+time.Hour), 99999, 0) // 第一个读数之前的：不配对
	used := []float64{0.20, 0.22, 0.26, 0.31, 0.36, 0.42, 0.44}
	at := now.Add(-3 * day)
	var paired int64
	for i, u := range used {
		f.reading(at, window("5 小时", 0.5, now.Add(time.Hour), 5*time.Hour), window("每周", 1-u, reset, week))
		if i+1 < len(used) {
			// 到下一个读数之间用掉的：每 1% 是 1000 Token、每 Token 10 纳美元。
			tok := int64((used[i+1]-u)*100000 + 0.5)
			f.usage(at.Add(30*time.Minute), tok, tok*10)
			if used[i+1] > 0.26+1e-9 {
				paired += tok
			}
		}
		at = at.Add(time.Hour)
	}
	f.usage(now.Add(-time.Minute), 500, 5000) // 当前读数之后完成的：不配对，算进本周期的用量

	w, m := f.forecast()
	if w.Reason != "" || w.Extrapolated || w.Days != 7 || w.Preliminary || w.CostIncomplete {
		t.Fatalf("weekly = %+v", w)
	}
	if w.Tokens != 100000 || w.CostNanos == nil || *w.CostNanos != 1_000_000 {
		t.Fatalf("weekly tokens = %d cost = %v (paired %d)", w.Tokens, w.CostNanos, paired)
	}
	if w.Source == nil || w.Source.Window.Name != "每周" || !w.Source.ObservedAt.Equal(at.Add(-time.Hour)) {
		t.Fatalf("source = %+v", w.Source)
	}
	if want := int64(99999 + 24000 + 500); w.Source.Usage.Tokens != want {
		t.Fatalf("cycle tokens = %d, want %d", w.Source.Usage.Tokens, want)
	}
	if !m.Extrapolated || m.Days != 30 || m.Tokens != 428571 || m.Source == nil || m.Source.Window.Name != "每周" {
		t.Fatalf("monthly = %+v", m)
	}
}

// 整个周期都在号池里的账号：读数不够时按本周期累计 ÷ 已用比例；有没算出费用的用量时标出来。
func TestForecastCumulative(t *testing.T) {
	now := time.Now()
	reset := now.Add(3 * day)
	start := reset.Add(-week)
	f := newForecastEnv(t, now, start.Add(-day))
	f.usage(start.Add(-time.Hour), 50000, 0) // 上一周期的
	f.usage(start.Add(time.Hour), 10000, 100000)
	f.usage(start.Add(day), 10000, 100000)
	f.usage(start.Add(2*day), 10000, -1)
	f.reading(now.Add(-time.Hour), window("每周", 0.70, reset, week))
	w, _ := f.forecast()
	if w.Reason != "" || w.Tokens != 100000 || w.CostNanos == nil || *w.CostNanos != 666667 || !w.CostIncomplete || w.Preliminary {
		t.Fatalf("weekly = %+v cost %v", w, w.CostNanos)
	}
}

// Free 号只有 30 天窗口：每月用它，每周按 7/30 折算；进度不到 10% 标初步。
func TestForecastMonthlyWindow(t *testing.T) {
	now := time.Now()
	reset := now.Add(10 * day)
	start := reset.Add(-30 * day)
	f := newForecastEnv(t, now, start.Add(-day))
	f.usage(start.Add(day), 8000, 80000)
	f.reading(now.Add(-time.Hour), window("30 天", 0.92, reset, 30*day))
	w, m := f.forecast()
	if m.Reason != "" || m.Extrapolated || m.Days != 30 || m.Tokens != 100000 || !m.Preliminary {
		t.Fatalf("monthly = %+v", m)
	}
	if w.Reason != "" || !w.Extrapolated || w.Days != 7 || w.Tokens != 23333 || *w.CostNanos != 233333 {
		t.Fatalf("weekly = %+v", w)
	}
}

// 只有一段时标初步。
func TestForecastOneBlock(t *testing.T) {
	now := time.Now()
	reset := now.Add(2 * day)
	f := newForecastEnv(t, now, reset.Add(-week+day))
	f.reading(now.Add(-2*time.Hour), window("每周", 0.80, reset, week))
	f.usage(now.Add(-90*time.Minute), 7000, 70000)
	f.reading(now.Add(-time.Hour), window("每周", 0.73, reset, week))
	w, _ := f.forecast()
	if w.Reason != "" || w.Tokens != 100000 || !w.Preliminary {
		t.Fatalf("weekly = %+v", w)
	}
}

func TestForecastReasons(t *testing.T) {
	now := time.Now()
	reset := now.Add(2 * day)
	start := reset.Add(-week)
	cases := []struct {
		name   string
		joined time.Time
		setup  func(f *forecastEnv)
		reason string
	}{
		{"只有短窗口", start.Add(-day), func(f *forecastEnv) {
			f.reading(now.Add(-time.Hour), window("5 小时", 0.2, now.Add(time.Hour), 5*time.Hour))
		}, "没有每周或更长的额度窗口"},
		{"用得太少", start.Add(-day), func(f *forecastEnv) {
			f.usage(start.Add(day), 3000, 0)
			f.reading(now.Add(-time.Hour), window("每周", 0.97, reset, week))
		}, "已用不到 5%，暂时没法预测"},
		{"中途加入", start.Add(day), func(f *forecastEnv) {
			f.usage(start.Add(2*day), 3000, 0)
			f.reading(now.Add(-time.Hour), window("每周", 0.60, reset, week))
		}, "账号在本周期中途加入，再用掉 5% 后能预测"},
		{"额度回落", start.Add(-day), func(f *forecastEnv) {
			f.usage(start.Add(day), 40000, 0)
			f.reading(now.Add(-3*time.Hour), window("每周", 0.60, reset, week))
			f.reading(now.Add(-2*time.Hour), window("每周", 0.98, reset, week))
			f.usage(now.Add(-90*time.Minute), 2000, 0)
			f.reading(now.Add(-time.Hour), window("每周", 0.96, reset, week))
		}, "额度回落过（如用了重置卡），再用掉 5% 后能预测"},
		{"到了重置时间", start.Add(-day), func(f *forecastEnv) {
			f.reading(now.Add(-time.Hour), window("每周", 0.5, now.Add(-time.Minute), week))
		}, "额度窗口已到重置时间，刷新额度后再看"},
		{"没有网关用量", start.Add(-day), func(f *forecastEnv) {
			f.reading(now.Add(-time.Hour), window("每周", 0.70, reset, week))
		}, "本周期没有经过网关的用量"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newForecastEnv(t, now, c.joined)
			c.setup(f)
			w, m := f.forecast()
			if w.Reason != c.reason || m.Reason != c.reason || w.Tokens != 0 || w.CostNanos != nil {
				t.Fatalf("weekly = %+v, monthly = %+v", w, m)
			}
			if (w.Source == nil) != (c.reason == "没有每周或更长的额度窗口") {
				t.Fatalf("source = %+v", w.Source)
			}
		})
	}
}

// 读数：只记账号级、至少 7 天的窗口，已用比例变了 1 个百分点以上或换了一轮才记；没变也记下看到的时间。
// 后台刷新额度时也记。
func TestQuotaSamplesObserve(t *testing.T) {
	q := newQuotaSamples()
	now := time.Now()
	reset := now.Add(3 * day)
	weekly := window("每周", 0.80, reset, week)
	model := window("m 每周", 0.5, reset, week)
	model.Models = []string{"m"}
	short := window("5 小时", 0.5, now.Add(time.Hour), 5*time.Hour)
	if got := q.observe(1, []upstream.QuotaWindow{short, model, weekly}, now); len(got) != 1 || got[0].Remaining != 0.80 || got[0].PeriodMs != week.Milliseconds() {
		t.Fatalf("first = %+v", got)
	}
	steps := []struct {
		remaining float64
		reset     time.Time
		saved     bool
	}{
		{0.80, reset, false},
		{0.795, reset.Add(time.Minute), false}, // 不到 1 个百分点、重置时间抖了一下
		{0.79, reset, true},
		{0.79, reset.Add(time.Hour), true}, // 换了一轮
	}
	for i, s := range steps {
		at := now.Add(time.Duration(i+1) * time.Minute)
		got := q.observe(1, []upstream.QuotaWindow{window("每周", s.remaining, s.reset, week)}, at)
		if (len(got) == 1) != s.saved {
			t.Fatalf("step %d: %+v", i, got)
		}
		if seen, ok := q.seenAt(1, week); !ok || !seen.Equal(at) {
			t.Fatalf("step %d seen = %v", i, seen)
		}
	}
	if _, ok := q.seenAt(2, week); ok {
		t.Fatal("other account seen")
	}

	e := newAutoEnv(t)
	e.upstreamQuota(0.5, 0.75, 2*day)
	got, err := e.store.QuotaSamples(context.Background(), e.ids["a"], week.Milliseconds(), 0, time.Now().Add(time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Remaining != 0.75 {
		t.Fatalf("refreshed samples = %+v", got)
	}
}
