package relay

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

func init() { resetAutoGap = 0 }

// autoEnv 是自动用卡的测试环境：账号 a 有两张卡，自动用卡全局开着（阈值 0、到期前 1 小时）。
type autoEnv struct {
	*env
	ra *resetAuto
}

func newAutoEnv(t *testing.T) *autoEnv {
	t.Helper()
	e := newEnv(t, "a")
	p := e.relay.Policy()
	p.ResetCreditAuto = ResetCreditAuto{Enabled: true, Lead: time.Hour}
	e.relay.SetPolicy(p)
	return &autoEnv{env: e, ra: newResetAuto(nil)}
}

// upstreamQuota 设置上游的额度窗口（5 小时、每周），并刷新到库和号池。
func (e *autoEnv) upstreamQuota(short, weekly float64, weeklyReset time.Duration) {
	e.t.Helper()
	now := time.Now()
	e.up.SetQuota("a",
		mockupstream.Window{Name: "5 小时", Remaining: short, Reset: now.Add(3 * time.Hour), Period: 5 * time.Hour},
		mockupstream.Window{Name: "每周", Remaining: weekly, Reset: now.Add(weeklyReset), Period: 7 * 24 * time.Hour})
	e.refresh()
}

// refresh 从上游刷新账号的额度（含重置卡张数）并重载号池。
func (e *autoEnv) refresh() {
	e.t.Helper()
	ctx := context.Background()
	a, err := e.store.GetAccount(ctx, e.enc, e.ids["a"])
	if err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := e.relay.refreshAccount(ctx, a, upstream.PartQuota, false); err != nil {
		e.t.Fatal(err)
	}
	if err := e.relay.Reload(ctx); err != nil {
		e.t.Fatal(err)
	}
}

// round 跑一轮自动用卡，返回这一轮发的事件。
func (e *autoEnv) round() []Event {
	e.t.Helper()
	var events []Event
	e.relay.SetEventHandler(func(ev Event) {
		if ev.Type == EventResetCreditUsed {
			events = append(events, ev)
		}
	})
	e.relay.autoResetRound(context.Background(), e.ra)
	return events
}

// credits 返回库里记的可用张数。
func (e *autoEnv) credits() int {
	e.t.Helper()
	a, err := e.store.GetAccount(context.Background(), e.enc, e.ids["a"])
	if err != nil {
		e.t.Fatal(err)
	}
	if a.ResetCredits == nil {
		return -1
	}
	return *a.ResetCredits
}

func TestResetAutoQuota(t *testing.T) {
	e := newAutoEnv(t)
	now := time.Now()
	e.up.SetResetCredits("a",
		mockupstream.ResetCredit{ID: "late", Status: "available", Title: "Late", Expires: now.Add(20 * 24 * time.Hour)},
		mockupstream.ResetCredit{ID: "early", Status: "available", Title: "Early", Expires: now.Add(10 * 24 * time.Hour)})

	// 每周额度还有：不用卡。
	e.upstreamQuota(0.2, 0.3, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 || e.credits() != 2 {
		t.Fatalf("quota left: events %v, credits %d", ev, e.credits())
	}
	// 只是 5 小时用完：不用卡（只看周期最长的窗口）。
	e.upstreamQuota(0, 0.3, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("short window only: %v", ev)
	}
	// 每周用完：用最早到期的那张，额度回满。
	e.upstreamQuota(0, 0, 4*24*time.Hour)
	ev := e.round()
	if len(ev) != 1 || ev[0].Rule != ResetRuleQuota || ev[0].Credit != "Early" || ev[0].AccountID != e.ids["a"] {
		t.Fatalf("weekly exhausted: %+v", ev)
	}
	if e.credits() != 1 {
		t.Fatalf("credits after use: %d", e.credits())
	}
	if w := longWindow(e.relay.pool.Accounts()[0].Quota()); w == nil || w.Remaining != 1 {
		t.Fatalf("quota not refreshed after use: %+v", w)
	}

	// 用过之后额度又显示用完（比如上游没把这个窗口重置）：没看到恢复前不再用。
	e.upstreamQuota(0, 0, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 || e.credits() != 1 {
		t.Fatalf("must wait for recovery: events %v, credits %d", ev, e.credits())
	}
	// 看到恢复后再用完：可以再用。
	e.upstreamQuota(1, 0.5, 4*24*time.Hour)
	e.round()
	e.upstreamQuota(0, 0, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 1 || ev[0].Credit != "Late" || e.credits() != 0 {
		t.Fatalf("after recovery: events %+v, credits %d", ev, e.credits())
	}
}

func TestResetAutoNearReset(t *testing.T) {
	e := newAutoEnv(t)
	e.up.SetResetCredits("a", mockupstream.ResetCredit{ID: "c1", Status: "available", Expires: time.Now().Add(10 * 24 * time.Hour)})
	// 每周额度用完，但半小时后就自己重置：不用卡。
	e.upstreamQuota(0, 0, 30*time.Minute)
	if ev := e.round(); len(ev) != 0 || e.credits() != 1 {
		t.Fatalf("near reset: events %v, credits %d", ev, e.credits())
	}
	// 到了调度上限也算用完。
	e.upstreamQuota(0.5, 0.1, 4*24*time.Hour)
	if _, err := e.store.PatchAccountsQuotaSettings(context.Background(), []int64{e.ids["a"]},
		map[string]store.QuotaSettingPatch{"每周": {Limit: new(90)}}); err != nil {
		t.Fatal(err)
	}
	e.refresh()
	if ev := e.round(); len(ev) != 1 || ev[0].Rule != ResetRuleQuota {
		t.Fatalf("capped: %+v", ev)
	}
}

func TestResetAutoExpiry(t *testing.T) {
	e := newAutoEnv(t)
	now := time.Now()
	e.up.SetResetCredits("a",
		mockupstream.ResetCredit{ID: "soon", Status: "available", Title: "Soon", Expires: now.Add(30 * time.Minute)},
		mockupstream.ResetCredit{ID: "later", Status: "available", Expires: now.Add(10 * 24 * time.Hour)})

	// 额度全满：快到期也不用（上游不会扣卡）。
	e.upstreamQuota(1, 1, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 || e.credits() != 2 {
		t.Fatalf("full quota: events %v, credits %d", ev, e.credits())
	}
	// 用过一点：快到期的那张用掉，另一张留着。
	e.upstreamQuota(0.9, 0.95, 4*24*time.Hour)
	ev := e.round()
	if len(ev) != 1 || ev[0].Rule != ResetRuleExpiry || ev[0].Credit != "Soon" || e.credits() != 1 {
		t.Fatalf("expiring: events %+v, credits %d", ev, e.credits())
	}
	e.upstreamQuota(0.9, 0.95, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 || e.credits() != 1 {
		t.Fatalf("other card is not due: events %v, credits %d", ev, e.credits())
	}

	// 到期前多久设成 0：不按到期用。
	e.up.SetResetCredits("a", mockupstream.ResetCredit{ID: "soon2", Status: "available", Expires: time.Now().Add(10 * time.Minute)})
	p := e.relay.Policy()
	p.ResetCreditAuto.Lead = 0
	e.relay.SetPolicy(p)
	e.upstreamQuota(0.9, 0.95, 4*24*time.Hour)
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("lead 0: %v", ev)
	}
}

func TestResetAutoSwitch(t *testing.T) {
	e := newAutoEnv(t)
	e.up.SetResetCredits("a", mockupstream.ResetCredit{ID: "c1", Status: "available", Expires: time.Now().Add(10 * 24 * time.Hour)})
	e.upstreamQuota(0, 0, 4*24*time.Hour)
	ctx := context.Background()

	// 账号单独关：全局开着也不用。
	if err := e.store.SetAccountAutoResetCredits(ctx, e.ids["a"], new(false)); err != nil {
		t.Fatal(err)
	}
	e.refresh()
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("account off: %v", ev)
	}
	// 全局关、账号单独开：用。
	p := e.relay.Policy()
	p.ResetCreditAuto.Enabled = false
	e.relay.SetPolicy(p)
	if err := e.store.SetAccountAutoResetCredits(ctx, e.ids["a"], new(true)); err != nil {
		t.Fatal(err)
	}
	e.refresh()
	if ev := e.round(); len(ev) != 1 {
		t.Fatalf("account on: %v", ev)
	}
}

func TestResetAutoRetry(t *testing.T) {
	e := newAutoEnv(t)
	e.up.SetResetCredits("a", mockupstream.ResetCredit{ID: "c1", Status: "available", Expires: time.Now().Add(10 * 24 * time.Hour)})
	e.upstreamQuota(0, 0, 4*24*time.Hour)

	// 查卡失败：不记明细，10 分钟内不再查。
	st := e.ra.state(e.ids["a"])
	e.up.FailControl("a", http.StatusInternalServerError)
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("list failed: %v", ev)
	}
	if !st.listedAt.IsZero() {
		t.Fatal("list failed but credits recorded")
	}
	e.up.FailControl("a", 0)
	e.round()
	if !st.listedAt.IsZero() {
		t.Fatal("relisted before resetAutoListRetry")
	}

	// 用卡失败（上游 500）：同一轮里查卡和用卡挨着，切不开，先替它查好卡，再让用卡失败。记下幂等键，过一阵用同一个键再试。
	credits, available, err := e.relay.ResetCredits(context.Background(), e.relay.pool.Accounts()[0].Account)
	if err != nil {
		t.Fatal(err)
	}
	st.setCredits(credits, available, time.Now())
	e.up.FailControl("a", http.StatusInternalServerError)
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("use failed: %v", ev)
	}
	key := st.keys["c1"]
	if key == "" || st.notBefore["c1"].Before(time.Now().Add(resetAutoRetry-time.Minute)) {
		t.Fatalf("failed use must keep the key and back off: key %q, notBefore %v", key, st.notBefore["c1"])
	}
	// 退避期间不试；到时用同一个键再试，成功。
	e.up.FailControl("a", 0)
	if ev := e.round(); len(ev) != 0 {
		t.Fatalf("retried during backoff: %v", ev)
	}
	st.notBefore["c1"] = time.Now().Add(-time.Second)
	if ev := e.round(); len(ev) != 1 || e.credits() != 0 {
		t.Fatalf("retry: events %v, credits %d", ev, e.credits())
	}
	if _, ok := st.keys["c1"]; ok {
		t.Fatal("key must be dropped after success")
	}
}

func TestResetAutoStaleQuota(t *testing.T) {
	e := newAutoEnv(t)
	e.up.SetResetCredits("a", mockupstream.ResetCredit{ID: "c1", Status: "available", Expires: time.Now().Add(10 * 24 * time.Hour)})
	e.upstreamQuota(0, 0, 4*24*time.Hour)
	// 上游的额度其实已经恢复，本地还是旧的：上游说没有要重置的，不扣卡；刷新额度，这张卡过一阵再试。
	now := time.Now()
	e.up.SetQuota("a",
		mockupstream.Window{Name: "5 小时", Remaining: 1, Reset: now.Add(3 * time.Hour), Period: 5 * time.Hour},
		mockupstream.Window{Name: "每周", Remaining: 1, Reset: now.Add(4 * 24 * time.Hour), Period: 7 * 24 * time.Hour})
	if ev := e.round(); len(ev) != 0 || e.credits() != 1 {
		t.Fatalf("stale quota: events %v, credits %d", ev, e.credits())
	}
	st := e.ra.state(e.ids["a"])
	if st.notBefore["c1"].Before(time.Now().Add(resetAutoSkip-time.Minute)) || st.keys["c1"] != "" {
		t.Fatalf("nothing to reset must skip the card for a while: %+v", st)
	}
	if w := longWindow(e.relay.pool.Accounts()[0].Quota()); w == nil || w.Remaining != 1 {
		t.Fatalf("quota must be refreshed: %+v", w)
	}
}
