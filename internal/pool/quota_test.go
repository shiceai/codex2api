package pool

import (
	"context"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

func TestLowQuotaAvoidance(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5")
	c := f.addAccount("c@example.com", "enabled", "claude-sonnet-4.5") // 没有额度信息，视为正常
	reset := time.Now().Add(240 * time.Hour)
	f.setUsage(a, "KIRO PRO", 95, 100, reset)
	f.setUsage(b, "KIRO PRO", 40, 100, reset)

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
	f.setUsage(a, "KIRO PRO", 98, 100, time.Now().Add(time.Hour))
	f.setUsage(b, "KIRO PRO", 100, 100, time.Now().Add(time.Hour))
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
	f.setUsage(a, "KIRO PRO", 10, 100, reset)
	f.setUsage(b, "KIRO PRO", 100, 100, reset)
	time.Sleep(5 * time.Millisecond)

	quota := string(kiro.KindQuotaExhausted)
	f.pool.Cooldown(ctx, a, time.Now().Add(3*time.Hour), quota, "m1")        // 额度已恢复：解除
	f.pool.Cooldown(ctx, a, time.Now().Add(3*time.Hour), "rate_limit", "m2") // 不是额度耗尽：保留
	f.pool.Cooldown(ctx, b, time.Now().Add(3*time.Hour), quota, "m1")        // 额度仍是 0：保留

	// 额度是冷却之前查的，不能据此解除。
	if n := f.pool.ReconcileCooldowns(ctx); n != 0 {
		t.Fatalf("stale quota cleared %d cooldowns", n)
	}

	time.Sleep(5 * time.Millisecond)
	f.setUsage(a, "KIRO PRO", 10, 100, reset)
	f.setUsage(b, "KIRO PRO", 100, 100, reset)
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
