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
	f.setQuota(a, "pro", 0.05, reset)
	f.setQuota(b, "pro", 0.6, reset)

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
	f.setQuota(a, "pro", 0.02, time.Now().Add(time.Hour))
	f.setQuota(b, "pro", 0.01, time.Now().Add(time.Hour))
	f.pool.SetLowQuota(0.1)
	if got := f.selectIDs("m", 4); got[a] != 2 || got[b] != 2 {
		t.Fatalf("all low: want no avoidance, got %v", got)
	}
}

// 套餐额度用完（不限模型的窗口剩 0、还没到重置）：没开点数续用或点数不能用时到重置为止不选；开了、点数能用时照常选，
// 但别的账号还有额度时先用别的；过了重置时间的不算用完。单独计额度的模型的窗口用完不算套餐用完。
func TestPlanExhaustedCredits(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m")
	b := f.addAccount("b@example.com", "enabled", "m")
	reset := time.Now().Add(time.Hour)
	f.setQuota(a, "pro", 0, reset)
	f.setQuota(b, "pro", 0.5, reset)
	if got := f.selectIDs("m", 4); got[b] != 4 {
		t.Fatalf("用完的账号不该选：%v", got)
	}
	// 只剩用完的账号：不选，最早可用是重置时间。
	onlyA := map[int64]bool{b: true}
	_, err := f.pool.Select(nil, "m", onlyA, 0)
	var ue *UnavailableError
	if !errors.As(err, &ue) || !ue.RetryAt.Equal(reset.Truncate(time.Millisecond)) {
		t.Fatalf("只剩用完的账号：%v", err)
	}

	setCredits := func(id int64, c *upstream.Credits, on bool) {
		t.Helper()
		if err := f.store.UpdateAccountSnapshot(ctx, id, store.AccountSnapshot{CreditsJSON: upstream.MarshalCredits(c)}, false); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SetAccountUseCredits(ctx, id, on); err != nil {
			t.Fatal(err)
		}
		f.reload()
	}
	// 有点数但没开点数续用：照样不选。
	setCredits(a, &upstream.Credits{Usable: true, Balance: "10"}, false)
	if _, err := f.pool.Select(nil, "m", onlyA, 0); !errors.As(err, &ue) {
		t.Fatalf("没开点数续用：%v", err)
	}
	// 开了、点数不能用：不选。
	setCredits(a, &upstream.Credits{Balance: "0"}, true)
	if _, err := f.pool.Select(nil, "m", onlyA, 0); !errors.As(err, &ue) {
		t.Fatalf("点数不能用：%v", err)
	}
	// 开了、点数能用：只剩它时选它。
	setCredits(a, &upstream.Credits{Usable: true, Balance: "10"}, true)
	lease, err := f.pool.Select(nil, "m", onlyA, 0)
	if err != nil || lease.Account.ID != a {
		t.Fatalf("点数续用：%v %v", lease, err)
	}
	lease.Release()
	// 别的账号能用时先用别的，会话粘性在它上面也换走。
	lease, err = f.pool.Select(nil, "m", nil, a)
	if err != nil || lease.Account.ID != b || lease.Affinity != AffinityQuotaOut {
		t.Fatalf("先用有额度的账号：%+v %v", lease, err)
	}
	lease.Release()
	if f.pool.Recoverable(nil, a, "m", time.Minute) {
		t.Fatal("要扣点数的不算恢复")
	}
	// 内存里换上点数（响应头带来的）马上生效。
	f.pool.SetCredits(a, &upstream.Credits{Balance: "0"})
	if _, err := f.pool.Select(nil, "m", onlyA, 0); !errors.As(err, &ue) {
		t.Fatalf("响应头报点数不能用了：%v", err)
	}

	// 过了重置时间的不算用完；单独计额度的模型的窗口用完也不算。
	f.setWindows(a, "pro", upstream.QuotaWindow{Name: "5 小时", Remaining: 0, Reset: time.Now().Add(-time.Minute), Period: 5 * time.Hour},
		upstream.QuotaWindow{Name: "m 每周", Models: []string{"m"}, Remaining: 0, Reset: reset, Period: 7 * 24 * time.Hour})
	setCredits(a, &upstream.Credits{}, false)
	lease, err = f.pool.Select(nil, "m", onlyA, 0)
	if err != nil || lease.Account.ID != a {
		t.Fatalf("没用完套餐额度：%v %v", lease, err)
	}
	lease.Release()
}

// 额度耗尽的冷却在冷却之后查到额度有剩余时提前解除；冷却之前查的额度、仍然用完的、别的原因的冷却不动。
func TestReconcileCooldowns(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m1", "m2")
	b := f.addAccount("b@example.com", "enabled", "m1")
	reset := time.Now().Add(240 * time.Hour)
	f.setQuota(a, "pro", 0.9, reset)
	f.setQuota(b, "pro", 0, reset)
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
	f.setQuota(a, "pro", 0.9, reset)
	f.setQuota(b, "pro", 0, reset)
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
	f.setWindows(a, "pro",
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

	f.setWindows(a, "pro",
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
	f.setWindows(a, "pro",
		upstream.QuotaWindow{Name: "5 小时", Remaining: 0.1, Reset: resetA},
		upstream.QuotaWindow{Name: "spark 5 小时", Models: []string{"spark"}, Remaining: 0.5, Reset: resetA})
	f.setQuota(b, "pro", 0.3, resetB)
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
	f.setWindows(b, "pro", upstream.QuotaWindow{Name: "5 小时", Remaining: 0, Reset: time.Now().Add(-time.Minute)})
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

// 开了点数续用的账号，额度耗尽的冷却在冷却之后查到点数能用时提前解除；没开的照旧等额度恢复。
func TestReconcileCooldownsCredits(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "m")
	b := f.addAccount("b@example.com", "enabled", "m")
	reset := time.Now().Add(time.Hour)
	credits := upstream.MarshalCredits(&upstream.Credits{Usable: true, Balance: "10"})
	for _, id := range []int64{a, b} {
		if err := f.store.UpdateAccountSnapshot(ctx, id, store.AccountSnapshot{CreditsJSON: credits}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetAccountUseCredits(ctx, a, true); err != nil {
		t.Fatal(err)
	}
	f.setQuota(a, "pro", 0, reset)
	f.setQuota(b, "pro", 0, reset)
	time.Sleep(5 * time.Millisecond)
	quota := string(upstream.KindQuotaExhausted)
	f.pool.Cooldown(ctx, a, reset, quota, "m")
	f.pool.Cooldown(ctx, a, reset, quota, "gpt-image-2") // 生图另有额度，不因点数解除
	f.pool.Cooldown(ctx, b, reset, quota, "m")
	if n := f.pool.ReconcileCooldowns(ctx); n != 0 {
		t.Fatalf("点数是冷却之前查的，不能据此解除：%d", n)
	}
	time.Sleep(5 * time.Millisecond)
	f.setQuota(a, "pro", 0, reset)
	f.setQuota(b, "pro", 0, reset)
	if n := f.pool.ReconcileCooldowns(ctx); n != 1 {
		t.Fatalf("解除了 %d 条，应只解除开了点数续用的", n)
	}
	if cds := f.pool.Cooldowns(); len(cds[a]) != 1 || cds[a][0].Model != "gpt-image-2" || len(cds[b]) != 1 {
		t.Fatalf("cooldowns = %v", cds)
	}
}
