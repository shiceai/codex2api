package relay

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

func init() { openGap = 0 }

func TestReconcileOpens(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	w := func(remaining float64, reset time.Duration) []upstream.QuotaWindow {
		return []upstream.QuotaWindow{{Name: "5 小时", Remaining: remaining, Reset: now.Add(reset), Period: 5 * time.Hour}}
	}

	// 没登记时登记查到的重置时间；空闲窗口的重置时间随查询往后滚，登记后不跟着推迟。
	prog := map[string]store.WindowOpen{}
	reconcileOpens(prog, w(1, 5*time.Hour), now, time.Time{})
	if p := prog["5 小时"]; p.ResetAt != ms(5*time.Hour) || p.ObservedUsed {
		t.Fatalf("register: %+v", p)
	}
	reconcileOpens(prog, w(1, 6*time.Hour), now.Add(time.Hour), time.Time{})
	if p := prog["5 小时"]; p.ResetAt != ms(5*time.Hour) {
		t.Fatalf("registered reset must not move: %+v", p)
	}

	// 重置之后有人用过：这一轮处理完，登记下一轮。
	prog = map[string]store.WindowOpen{"5 小时": {ResetAt: ms(-10 * time.Minute)}}
	reconcileOpens(prog, w(0.98, 5*time.Hour), now, now.Add(-time.Minute))
	if p := prog["5 小时"]; p.CompletedAt != ms(-10*time.Minute) || p.ResetAt != ms(5*time.Hour) {
		t.Fatalf("used after reset: %+v", p)
	}
	// 没有成功记录（如重启后），但额度显示新一轮已有用量，也算用过。
	prog = map[string]store.WindowOpen{"5 小时": {ResetAt: ms(-10 * time.Minute)}}
	reconcileOpens(prog, w(0.95, 4*time.Hour), now, time.Time{})
	if p := prog["5 小时"]; p.CompletedAt != ms(-10*time.Minute) {
		t.Fatalf("used by quota: %+v", p)
	}
	// 重置前的用量不算：还在等开窗。
	prog = map[string]store.WindowOpen{"5 小时": {ResetAt: ms(-10 * time.Minute)}}
	reconcileOpens(prog, w(1, 5*time.Hour), now, now.Add(-20*time.Minute))
	if p := prog["5 小时"]; p.ResetAt != ms(-10*time.Minute) || p.CompletedAt != 0 {
		t.Fatalf("idle after reset: %+v", p)
	}

	// 上游提前重置：本轮看到过用量，登记的重置时间之前额度归零，改成看到归零的时间。
	prog = map[string]store.WindowOpen{}
	reconcileOpens(prog, w(0.5, 2*time.Hour), now, time.Time{})
	if p := prog["5 小时"]; !p.ObservedUsed {
		t.Fatalf("observed used: %+v", p)
	}
	later := now.Add(10 * time.Minute)
	reconcileOpens(prog, w(1, 5*time.Hour), later, time.Time{})
	if p := prog["5 小时"]; p.ResetAt != later.UnixMilli() || p.ObservedUsed {
		t.Fatalf("early reset: %+v", p)
	}
}

// openEnv 是开窗测试的环境：账号都有模型 m1，keys 里的账号给 5 小时窗口设重置后开窗。
func openEnv(t *testing.T, keys ...string) *env {
	t.Helper()
	e := newEnv(t, keys...)
	open := "m1"
	for _, k := range keys {
		e.setCatalog(k, "m1")
		if _, err := e.store.PatchAccountsQuotaSettings(context.Background(), []int64{e.ids[k]},
			map[string]store.QuotaSettingPatch{"5 小时": {OpenModel: &open}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.relay.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) openProgress(key string) store.WindowOpen {
	e.t.Helper()
	all, err := e.store.WindowOpens(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return all[e.ids[key]]["5 小时"]
}

func (e *env) setOpenProgress(key string, p store.WindowOpen) {
	e.t.Helper()
	if err := e.store.SaveWindowOpens(context.Background(), e.ids[key], map[string]store.WindowOpen{"5 小时": p}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) runOpen(now time.Time) {
	e.relay.openWindows(context.Background(), &windowOpener{}, now)
}

func TestOpenAfterReset(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	idle := mockupstream.Window{Name: "5 小时", Remaining: 1, Reset: now.Add(5 * time.Hour).Truncate(time.Second), Period: 5 * time.Hour}
	week := mockupstream.Window{Name: "每周", Remaining: 0.7, Reset: now.Add(72 * time.Hour).Truncate(time.Second), Period: 168 * time.Hour}

	// 重置 6 分钟了还没人用：查额度、发一条开窗请求，这一轮处理完，登记下一轮；不记用量。
	e := openEnv(t, "a")
	e.up.SetQuota("a", idle, week)
	reset := now.Add(-6 * time.Minute).UnixMilli()
	e.setOpenProgress("a", store.WindowOpen{ResetAt: reset})
	e.runOpen(now)
	if e.gen("a") != 1 {
		t.Fatalf("want one open request, got %d", e.gen("a"))
	}
	body := e.up.LastBody("a")
	if body["model"] != "m1" || !strings.Contains(stringify(body["input"]), openPrompt) {
		t.Fatalf("open body: %v", body)
	}
	p := e.openProgress("a")
	if p.CompletedAt != reset || p.OpenedAt == 0 || p.ResetAt != idle.Reset.UnixMilli() {
		t.Fatalf("progress after open: %+v", p)
	}
	if logs, total, err := e.store.UsageLogs(ctx, store.UsageFilter{}, 10, 0); err != nil || total != 0 {
		t.Fatalf("open must not be recorded in usage: %d %v %v", total, logs, err)
	}
	// 下一轮还没到：不再发。
	e.runOpen(time.Now())
	if e.gen("a") != 1 {
		t.Fatalf("no second open, got %d", e.gen("a"))
	}

	// 还没过 5 分钟：不发。
	e2 := openEnv(t, "b")
	e2.up.SetQuota("b", idle)
	e2.setOpenProgress("b", store.WindowOpen{ResetAt: now.Add(-2 * time.Minute).UnixMilli()})
	e2.runOpen(now)
	if e2.gen("b") != 0 {
		t.Fatal("too early to open")
	}

	// 重置后有人用过：不开窗。
	e3 := openEnv(t, "c")
	e3.up.SetQuota("c", idle)
	e3.setOpenProgress("c", store.WindowOpen{ResetAt: now.Add(-6 * time.Minute).UnixMilli()})
	if status, _, _, err := e3.generate("m1", false); err != nil || status != 200 {
		t.Fatalf("generate: %d %v", status, err)
	}
	e3.runOpen(time.Now())
	if e3.gen("c") != 1 {
		t.Fatalf("used account must not be opened, gen=%d", e3.gen("c"))
	}
	if p := e3.openProgress("c"); p.CompletedAt == 0 {
		t.Fatalf("progress after use: %+v", p)
	}

	// 5 小时窗口空着，但每周额度用完了：不开窗，过一个间隔再看。
	e4 := openEnv(t, "d")
	e4.up.SetQuota("d", idle, mockupstream.Window{Name: "每周", Remaining: 0, Reset: now.Add(48 * time.Hour), Period: 168 * time.Hour})
	e4.setOpenProgress("d", store.WindowOpen{ResetAt: now.Add(-6 * time.Minute).UnixMilli()})
	e4.runOpen(now)
	if e4.gen("d") != 0 {
		t.Fatal("exhausted account must not be opened")
	}
	if p := e4.openProgress("d"); p.CompletedAt != 0 || p.RetryAt < now.Add(openDelay).UnixMilli() {
		t.Fatalf("retry later: %+v", p)
	}
	// 窗口自己用完了（重置时间在后面）：这一轮已在计时，等下一轮重置。
	e6 := openEnv(t, "g")
	full := mockupstream.Window{Name: "5 小时", Remaining: 0, Reset: now.Add(time.Hour).Truncate(time.Second), Period: 5 * time.Hour}
	e6.up.SetQuota("g", full)
	e6.setOpenProgress("g", store.WindowOpen{ResetAt: now.Add(-6 * time.Minute).UnixMilli()})
	e6.runOpen(now)
	if p := e6.openProgress("g"); e6.gen("g") != 0 || p.CompletedAt == 0 || p.ResetAt != full.Reset.UnixMilli() {
		t.Fatalf("exhausted window waits for its next reset: gen=%d %+v", e6.gen("g"), p)
	}

	// 开窗失败（限流）：照常冷却，这一轮不再重发。
	e5 := openEnv(t, "f")
	e5.up.SetQuota("f", idle)
	e5.up.Script("f", mockupstream.Capacity)
	e5.setOpenProgress("f", store.WindowOpen{ResetAt: now.Add(-6 * time.Minute).UnixMilli()})
	e5.runOpen(now)
	if p := e5.openProgress("f"); p.CompletedAt == 0 || p.OpenedAt != 0 {
		t.Fatalf("failed open: %+v", p)
	}
	if len(e5.relay.Cooldowns()[e5.ids["f"]]) == 0 {
		t.Fatal("failed open should cool the account down")
	}
}

func TestOpenScheduled(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 0, 10, 0, time.UTC)
	e := newEnv(t, "a", "b", "c", "d")
	for _, k := range []string{"a", "b", "c"} {
		e.setCatalog(k, "m1")
	}
	e.setCatalog("d", "m2")
	// a 空闲；b 的 5 小时窗口在计时；c 额度用完；d 没有这个模型。
	e.setQuota("a", upstream.QuotaWindow{Name: "5 小时", Remaining: 1, Reset: now.Add(5 * time.Hour), Period: 5 * time.Hour})
	e.setQuota("b", upstream.QuotaWindow{Name: "5 小时", Remaining: 0.6, Reset: now.Add(3 * time.Hour), Period: 5 * time.Hour})
	e.setQuota("c", upstream.QuotaWindow{Name: "每周", Remaining: 0, Reset: now.Add(48 * time.Hour), Period: 168 * time.Hour})
	p := e.relay.Policy()
	p.WindowOpen = WindowOpenSchedule{Enabled: true, Cron: []string{"0 16 * * *"}, Model: "m1", Timezone: "Asia/Shanghai"}
	e.relay.SetPolicy(p)

	o := &windowOpener{}
	// 不在设定的时刻：不运行。
	e.relay.openWindows(context.Background(), o, now.Add(time.Hour))
	if e.gen("a") != 0 {
		t.Fatal("not the scheduled minute")
	}
	// 上海 16:00 = UTC 08:00。
	e.relay.openWindows(context.Background(), o, now)
	if e.gen("a") != 1 || e.gen("b") != 0 || e.gen("c") != 0 || e.gen("d") != 0 {
		t.Fatalf("scheduled open: a=%d b=%d c=%d d=%d", e.gen("a"), e.gen("b"), e.gen("c"), e.gen("d"))
	}
	// 同一分钟不再运行，重启后（新的状态从库里读运行时刻）也不。
	e.relay.openWindows(context.Background(), o, now.Add(20*time.Second))
	cursor, _, _ := e.store.GetSetting(context.Background(), openCursorKey)
	o2 := &windowOpener{cursor: cursor}
	e.relay.openWindows(context.Background(), o2, now.Add(30*time.Second))
	if e.gen("a") != 1 {
		t.Fatalf("ran twice in the same minute: %d", e.gen("a"))
	}
	// 换了时区：不和旧时区的运行时刻比。
	p.WindowOpen = WindowOpenSchedule{Enabled: true, Cron: []string{"0 8 * * *"}, Model: "m1", Timezone: "UTC"}
	e.relay.SetPolicy(p)
	e.relay.openWindows(context.Background(), o2, now.Add(40*time.Second))
	if e.gen("a") != 2 {
		t.Fatalf("new timezone should run: %d", e.gen("a"))
	}
}

func stringify(v any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			b.WriteString(x)
		case []any:
			for _, i := range x {
				walk(i)
			}
		case map[string]any:
			for _, i := range x {
				walk(i)
			}
		}
	}
	walk(v)
	return b.String()
}
