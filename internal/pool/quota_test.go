package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

func TestLowQuotaAvoidance(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5")
	c := f.addAccount("c@example.com", "enabled", "claude-sonnet-4.5") // 没有额度信息，视为正常
	reset := time.Now().Add(240 * time.Hour)
	f.setQuota(a, upstream.TierPro, 0.05, reset)
	f.setQuota(b, upstream.TierPro, 0.6, reset)

	// 未设置阈值时不避让。
	if got := f.selectIDs("claude-sonnet-4.5", 6); got[a] != 2 || got[b] != 2 || got[c] != 2 {
		t.Fatalf("no threshold: %v", got)
	}

	f.pool.SetLowQuota(0.1)
	if got := f.selectIDs("claude-sonnet-4.5", 6); got[a] != 0 || got[b] != 3 || got[c] != 3 {
		t.Fatalf("threshold 10%%: want a avoided, got %v", got)
	}

	// 其他账号都不可用时，额度低的照样选。
	f.cooldown(b, "claude-sonnet-4.5", time.Minute)
	f.cooldown(c, "claude-sonnet-4.5", time.Minute)
	if got := f.selectIDs("claude-sonnet-4.5", 2); got[a] != 2 {
		t.Fatalf("only low account left: %v", got)
	}
}

func TestLowQuotaAllLow(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m")
	b := f.addAccount("b@example.com", "enabled", "m")
	f.setQuota(a, upstream.TierPro, 0.02, time.Now().Add(time.Hour))
	f.setQuota(b, upstream.TierPro, 0, time.Now().Add(time.Hour))
	f.pool.SetLowQuota(0.1)
	if got := f.selectIDs("m", 4); got[a] != 2 || got[b] != 2 {
		t.Fatalf("all low: want no avoidance, got %v", got)
	}
}

// 额度耗尽的冷却在冷却之后查到 credit 有剩余时提前解除；冷却之前查的额度、仍然用完的、别的原因的冷却不动。
func TestReconcileCooldowns(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m1", "m2")
	b := f.addAccount("b@example.com", "enabled", "m1")
	reset := time.Now().Add(240 * time.Hour)
	f.setQuota(a, upstream.TierPro, 0.9, reset)
	f.setQuota(b, upstream.TierPro, 0, reset)
	time.Sleep(5 * time.Millisecond)

	quota := string(upstream.KindQuotaExhausted)
	f.pool.Cooldown(ctx, a, time.Now().Add(3*time.Hour), quota, "m1")        // 额度已恢复：解除
	f.pool.Cooldown(ctx, a, time.Now().Add(3*time.Hour), "rate_limit", "m2") // 不是额度耗尽：保留
	f.pool.Cooldown(ctx, b, time.Now().Add(3*time.Hour), quota, "m1")        // 额度仍是 0：保留

	// 额度是冷却之前查的，不能据此解除。
	if n := f.pool.ReconcileCooldowns(ctx); n != 0 {
		t.Fatalf("stale quota cleared %d cooldowns", n)
	}

	time.Sleep(5 * time.Millisecond)
	f.setQuota(a, upstream.TierPro, 0.9, reset)
	f.setQuota(b, upstream.TierPro, 0, reset)
	if n := f.pool.ReconcileCooldowns(ctx); n != 1 {
		t.Fatalf("cleared %d cooldowns, want 1", n)
	}
	cds := f.pool.Cooldowns()
	if len(cds[a]) != 1 || cds[a][0].Model != "m2" || len(cds[b]) != 1 {
		t.Fatalf("cooldowns left: %v", cds)
	}

	// 库里也删了：重启后读回不再有 a 的 m1。
	rows, err := f.store.ActiveCooldowns(ctx, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("store has %d cooldowns, want 2", len(rows))
	}
}

// 额度窗口可以只适用于部分模型：避让只看请求的模型适用的窗口；额度用完时一起冷却的是共用窗口的模型，
// 有不限模型的窗口时是目录里的全部模型。
func TestModelScopedQuota(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m-big", "m-small", "m-other")
	b := f.addAccount("b@example.com", "enabled", "m-big", "m-small", "m-other")
	reset := time.Now().Add(time.Hour)
	f.setWindows(a, upstream.TierPro,
		upstream.QuotaWindow{Name: "big", Models: []string{"m-big", "m-small"}, Remaining: 0.02, Reset: reset},
		upstream.QuotaWindow{Name: "other", Models: []string{"m-other"}, Remaining: 0.8, Reset: reset})
	f.pool.SetLowQuota(0.1)
	if got := f.selectIDs("m-big", 4); got[a] != 0 || got[b] != 4 {
		t.Fatalf("m-big: want a avoided, got %v", got)
	}
	if got := f.selectIDs("m-other", 4); got[a] != 2 || got[b] != 2 {
		t.Fatalf("m-other: want no avoidance, got %v", got)
	}

	var acc *Account
	for _, x := range f.pool.Accounts() {
		if x.ID == a {
			acc = x
		}
	}
	if got := acc.QuotaPeers("m-small"); len(got) != 2 || got[0] != "m-small" || got[1] != "m-big" {
		t.Fatalf("peers of m-small: %v", got)
	}
	if left, ok := acc.QuotaLeft(""); !ok || left != 0.02 {
		t.Fatalf("tightest window: %v %v", left, ok)
	}

	f.setWindows(a, upstream.TierPro,
		upstream.QuotaWindow{Name: "week", Remaining: 0.5, Reset: reset},
		upstream.QuotaWindow{Name: "big", Models: []string{"m-big"}, Remaining: 0.5, Reset: reset})
	for _, x := range f.pool.Accounts() {
		if x.ID == a {
			acc = x
		}
	}
	if got := acc.QuotaPeers("m-big"); len(got) != 3 || got[0] != "m-big" {
		t.Fatalf("peers with a whole-account window: %v", got)
	}
}

// 调度上限：窗口已用到上限的账号不选（到重置为止），没设上限、没到上限的照常；都到了时返回最早重置的时间；
// 单独计额度的模型窗口只挡它管的模型；会话粘性的优先账号到了上限时记 quota_cap，且 5 分钟内不重置的算恢复不了。
func TestQuotaCap(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m", "spark")
	b := f.addAccount("b@example.com", "enabled", "m", "spark")
	resetA, resetB := time.Now().Add(2*time.Hour), time.Now().Add(time.Hour)
	f.setWindows(a, upstream.TierPro,
		upstream.QuotaWindow{Name: "5 小时", Remaining: 0.1, Reset: resetA},
		upstream.QuotaWindow{Name: "spark 5 小时", Models: []string{"spark"}, Remaining: 0.5, Reset: resetA})
	f.setQuota(b, upstream.TierPro, 0.3, resetB)
	limit := func(n int) *int { return &n }
	patch := func(id int64, window string, n int) {
		t.Helper()
		if _, err := f.store.PatchAccountsQuotaSettings(ctx, []int64{id}, map[string]store.QuotaSettingPatch{window: {Limit: limit(n)}}); err != nil {
			t.Fatal(err)
		}
		f.reload()
	}

	// 上限 95%：a 用了 90%，照常。
	patch(a, "5 小时", 95)
	if got := f.selectIDs("m", 4); got[a] != 2 || got[b] != 2 {
		t.Fatalf("under cap: %v", got)
	}
	// 上限 90%：a 到了，只选 b。
	patch(a, "5 小时", 90)
	if got := f.selectIDs("m", 4); got[a] != 0 || got[b] != 4 {
		t.Fatalf("a capped: %v", got)
	}
	lease, err := f.pool.Select(nil, "m", nil, a)
	if err != nil || lease.Account.ID != b || lease.Affinity != AffinityQuotaCap {
		t.Fatalf("prefer capped account: %+v %v", lease, err)
	}
	lease.Release()
	if f.pool.Recoverable(nil, a, "m", HoldWindow) {
		t.Fatal("capped until a reset hours away should not be recoverable")
	}
	// b 也到上限（用了 70%）：没号可选，最早可用是 b 的重置时间。
	patch(b, "5 小时", 70)
	_, err = f.pool.Select(nil, "m", nil, 0)
	var ue *UnavailableError
	if !errors.As(err, &ue) || !ue.RetryAt.Equal(resetB.Truncate(time.Millisecond)) {
		t.Fatalf("all capped: %v", err)
	}
	// 取消 b 的上限后恢复。
	patch(b, "5 小时", 0)
	if got := f.selectIDs("m", 2); got[b] != 2 {
		t.Fatalf("cap removed: %v", got)
	}
	if acc, err := f.store.GetAccount(ctx, f.enc, b); err != nil || len(acc.QuotaSettings) != 0 {
		t.Fatalf("zero setting should be removed: %+v %v", acc, err)
	}

	// 模型窗口：a 的 spark 窗口到上限只挡 spark；主窗口的上限也挡 spark（主窗口管全部模型）。
	patch(a, "5 小时", 0)
	patch(a, "spark 5 小时", 50)
	if got := f.selectIDs("spark", 4); got[a] != 0 {
		t.Fatalf("spark capped on a: %v", got)
	}
	if got := f.selectIDs("m", 4); got[a] != 2 {
		t.Fatalf("m not affected by the spark window: %v", got)
	}

	// 重置时间过了（额度还没刷新）不算到上限。
	f.setWindows(b, upstream.TierPro, upstream.QuotaWindow{Name: "5 小时", Remaining: 0, Reset: time.Now().Add(-time.Minute)})
	patch(b, "5 小时", 10)
	if got := f.selectIDs("m", 4); got[b] != 2 {
		t.Fatalf("reset passed: %v", got)
	}
}

func TestQuotaWindowCapped(t *testing.T) {
	now := time.Now()
	w := upstream.QuotaWindow{Remaining: 0.1, Reset: now.Add(time.Hour)}
	for _, c := range []struct {
		limit int
		want  bool
	}{{0, false}, {91, false}, {90, true}, {50, true}, {100, false}} {
		if got := w.Capped(c.limit, now); got != c.want {
			t.Errorf("limit %d: got %v", c.limit, got)
		}
	}
	if !(upstream.QuotaWindow{Remaining: 0}).Capped(100, now) {
		t.Error("exhausted window without reset time should be capped at 100")
	}
	if (upstream.QuotaWindow{Remaining: 0, Reset: now}).Capped(100, now) {
		t.Error("window at its reset time should not be capped")
	}
}
