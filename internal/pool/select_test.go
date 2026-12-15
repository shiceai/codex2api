package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

func TestSelectFiltersAndRoundRobin(t *testing.T) {
	f := newFixture(t)
	sonnet := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5", "claude-sonnet")
	unknown := f.addAccount("b@example.com", "enabled")                     // 目录未知，放行
	f.addAccount("d@example.com", "disabled", "claude-sonnet-4.5")          // 停用
	opusOnly := f.addAccount("e@example.com", "enabled", "claude-opus-4.5") // 不含该模型
	f.reload()

	got := f.selectIDs("claude-sonnet-4.5", 4)
	if len(got) != 2 || got[sonnet] != 2 || got[unknown] != 2 {
		t.Fatalf("应在 %d、%d 之间轮询各两次，实际 %v", sonnet, unknown, got)
	}
	got = f.selectIDs("claude-opus-4.5", 4)
	if len(got) != 2 || got[opusOnly] == 0 || got[unknown] == 0 {
		t.Fatalf("claude-opus-4.5 应选 %d 或 %d，实际 %v", opusOnly, unknown, got)
	}
}

func TestSelectReadsSnapshotNotStore(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.pick("claude-sonnet-4.5"); err != ErrNoAccount {
		t.Fatalf("未加载时应返回 ErrNoAccount，实际 %v", err)
	}

	id := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	if _, _, err := f.pick("claude-sonnet-4.5"); err != ErrNoAccount {
		t.Fatalf("入库但未 Reload 时不应选到账号，实际 %v", err)
	}
	f.reload()
	if got, _, err := f.pick("claude-sonnet-4.5"); err != nil || got != id {
		t.Fatalf("Reload 后应选到 %d，实际 %d %v", id, got, err)
	}

	if err := f.store.SetAccountStatus(context.Background(), id, "disabled", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.pick("claude-sonnet-4.5"); err != nil {
		t.Fatalf("停用但未 Reload 时仍按旧快照选号，实际 %v", err)
	}
	f.reload()
	if _, _, err := f.pick("claude-sonnet-4.5"); err != ErrNoAccount {
		t.Fatalf("停用并 Reload 后不应再选到，实际 %v", err)
	}
}

// 冷却按"账号 × 模型"生效：同一账号的其它模型不受影响；只延长不缩短；到期恢复。
func TestCooldownByModel(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5", "claude-opus-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5", "claude-opus-4.5")
	f.reload()

	f.cooldown(a, "claude-sonnet-4.5", time.Minute)
	if got := f.selectIDs("claude-sonnet-4.5", 3); len(got) != 1 || got[b] != 3 {
		t.Fatalf("claude-sonnet-4.5 应只选 %d，实际 %v", b, got)
	}
	if got := f.selectIDs("claude-opus-4.5", 4); len(got) != 2 {
		t.Fatalf("其它模型不应受影响，实际 %v", got)
	}

	f.cooldown(a, "claude-sonnet-4.5", time.Second)
	if until := f.pool.cooldowns[cooldownKey{a, "claude-sonnet-4.5"}].until; time.Until(until) < 30*time.Second {
		t.Fatalf("冷却被缩短到 %v", time.Until(until))
	}

	f.pool.cooldowns[cooldownKey{a, "claude-sonnet-4.5"}] = cooldown{until: time.Now().Add(-time.Second)}
	if got := f.selectIDs("claude-sonnet-4.5", 4); len(got) != 2 {
		t.Fatalf("冷却到期后应恢复轮询，实际 %v", got)
	}

	// 都在冷却：返回最早恢复的时间。
	f.cooldown(a, "claude-sonnet-4.5", 10*time.Minute)
	f.cooldown(b, "claude-sonnet-4.5", 2*time.Minute)
	_, _, err := f.pick("claude-sonnet-4.5")
	var ue *UnavailableError
	if !errors.As(err, &ue) || !errors.Is(err, ErrNoAccount) || ue.Busy {
		t.Fatalf("全部冷却时应返回 UnavailableError（也是 ErrNoAccount），实际 %v", err)
	}
	if left := time.Until(ue.RetryAt); left < 110*time.Second || left > 2*time.Minute {
		t.Fatalf("RetryAt 应为最早恢复的 b（约 2 分钟后），实际 %v 后", left)
	}
}

// 冷却写库，新号池读回后仍然生效；过期的不读回。
func TestCooldownPersisted(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5", "claude-sonnet")
	f.reload()
	f.cooldown(a, "claude-sonnet-4.5", time.Hour)

	restarted := New(f.store, f.enc)
	if err := restarted.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := restarted.LoadCooldowns(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Select(nil, "claude-sonnet-4.5", nil, 0); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("重启后冷却应仍生效，实际 %v", err)
	}
	if lease, err := restarted.Select(nil, "claude-sonnet", nil, 0); err != nil {
		t.Fatalf("其它模型不受影响：%v", err)
	} else {
		lease.Release()
	}
	got := restarted.Cooldowns()[a]
	if len(got) != 1 || got[0].Model != "claude-sonnet-4.5" || got[0].Reason != "rate_limit" {
		t.Fatalf("Cooldowns 应列出这条冷却：%+v", got)
	}
}

func TestSelectModelNotFound(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.pick("claude-sonnet-9"); err != ErrNoAccount {
		t.Fatalf("没有可调度账号时应返回 ErrNoAccount，实际 %v", err)
	}
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	f.reload()
	if _, _, err := f.pick("claude-sonnet-9"); err != ErrModelNotFound {
		t.Fatalf("没有账号能解析时应返回 ErrModelNotFound，实际 %v", err)
	}
	f.cooldown(a, "claude-sonnet-4.5", time.Minute)
	if _, _, err := f.pick("claude-sonnet-4.5"); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("能解析但都在冷却时应返回 ErrNoAccount，实际 %v", err)
	}
}

func TestLookup(t *testing.T) {
	f := newFixture(t)
	f.addAccount("a@example.com", "enabled", "claude-opus-5.5", "claude-sonnet-5.5")
	f.reload()
	if m, ok := f.pool.Lookup(nil, "claude-opus-5.5"); !ok || m.ID != "claude-opus-5.5" {
		t.Fatalf("应找到目录里的模型，实际 %+v %v", m, ok)
	}
	if _, ok := f.pool.Lookup(nil, "claude-opus-9"); ok {
		t.Fatal("不存在的模型不应解析成功")
	}
}

// 并发上限：默认值和账号单独设置都生效；满了的账号跳过，全满时返回 Busy；归还后恢复。
func TestConcurrencyLimit(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5")
	if err := f.store.SetAccountMaxConcurrency(context.Background(), b, 1); err != nil {
		t.Fatal(err)
	}
	f.reload()
	f.pool.SetDefaultConcurrency(UniformConcurrency(2))

	var leases []*Lease
	for range 3 {
		l, err := f.pool.Select(nil, "claude-sonnet-4.5", nil, 0)
		if err != nil {
			t.Fatalf("前 3 个请求应有名额（a 2 个、b 1 个）：%v", err)
		}
		leases = append(leases, l)
	}
	if f.pool.InFlight(a) != 2 || f.pool.InFlight(b) != 1 {
		t.Fatalf("a 应占 2 个、b 占 1 个，实际 %d、%d", f.pool.InFlight(a), f.pool.InFlight(b))
	}
	_, err := f.pool.Select(nil, "claude-sonnet-4.5", nil, 0)
	var ue *UnavailableError
	if !errors.As(err, &ue) || !ue.Busy || !ue.RetryAt.IsZero() {
		t.Fatalf("全满时应返回 Busy，实际 %v", err)
	}
	leases[0].Release()
	leases[0].Release() // 重复归还无副作用
	l, err := f.pool.Select(nil, "claude-sonnet-4.5", nil, 0)
	if err != nil || l.Account.ID != leases[0].Account.ID {
		t.Fatalf("归还后应能再选到同一账号：%v %v", l, err)
	}
	if got := f.pool.InFlight(leases[0].Account.ID); got != f.pool.Limit(leases[0].Account) {
		t.Fatalf("重复归还不应多减：%d", got)
	}
}

// InFlightAll 取所有账号当前并发的快照：占用为 0 的不在表里，返回的是副本（改它不影响号池）。
func TestInFlightAll(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5")
	f.reload()
	f.pool.SetDefaultConcurrency(UniformConcurrency(5))

	if got := f.pool.InFlightAll(); len(got) != 0 {
		t.Fatalf("没有进行中的请求时应为空，实际 %v", got)
	}

	var leases []*Lease
	for range 2 {
		l, err := f.pool.Select(nil, "claude-sonnet-4.5", map[int64]bool{b: true}, 0) // 固定选 a
		if err != nil {
			t.Fatal(err)
		}
		leases = append(leases, l)
	}
	l, err := f.pool.Select(nil, "claude-sonnet-4.5", map[int64]bool{a: true}, 0) // 选 b
	if err != nil {
		t.Fatal(err)
	}
	leases = append(leases, l)

	got := f.pool.InFlightAll()
	if got[a] != 2 || got[b] != 1 {
		t.Fatalf("a 应占 2、b 占 1，实际 %v", got)
	}
	// 快照是副本：改它不影响号池。
	got[a] = 99
	if f.pool.InFlight(a) != 2 {
		t.Fatalf("修改快照不应影响号池，实际 %d", f.pool.InFlight(a))
	}

	for _, l := range leases {
		l.Release()
	}
	if got := f.pool.InFlightAll(); len(got) != 0 {
		t.Fatalf("全部归还后应为空，实际 %v", got)
	}
}

// Acquire 在并发全满时等名额释放；等不到时返回 Busy；冷却（而不是并发满）时不等。
func TestAcquireWaitsForSlot(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	f.reload()
	f.pool.SetDefaultConcurrency(UniformConcurrency(1))
	held, err := f.pool.Select(nil, "claude-sonnet-4.5", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		held.Release()
	}()
	start := time.Now()
	l, err := f.pool.Acquire(context.Background(), nil, "claude-sonnet-4.5", nil, 0, false, 2*time.Second)
	if err != nil || time.Since(start) < 40*time.Millisecond {
		t.Fatalf("应等到名额释放后选到：%v（等了 %v）", err, time.Since(start))
	}
	start = time.Now()
	if _, err := f.pool.Acquire(context.Background(), nil, "claude-sonnet-4.5", nil, 0, false, 100*time.Millisecond); !errors.Is(err, ErrNoAccount) || time.Since(start) < 90*time.Millisecond {
		t.Fatalf("等不到时应在超时后返回：%v（等了 %v）", err, time.Since(start))
	}
	l.Release()

	f.cooldown(a, "claude-sonnet-4.5", time.Minute)
	start = time.Now()
	if _, err := f.pool.Acquire(context.Background(), nil, "claude-sonnet-4.5", nil, 0, false, time.Second); !errors.Is(err, ErrNoAccount) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("只是冷却时不应等：%v（等了 %v）", err, time.Since(start))
	}
}

// exclude 里的账号不再选；全被排除时返回不带 RetryAt、不 Busy 的 UnavailableError。
func TestSelectExclude(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5")
	f.reload()
	for range 3 {
		l, err := f.pool.Select(nil, "claude-sonnet-4.5", map[int64]bool{a: true}, 0)
		if err != nil || l.Account.ID != b {
			t.Fatalf("排除 a 后应只选 b：%v %v", l, err)
		}
		l.Release()
	}
	_, err := f.pool.Select(nil, "claude-sonnet-4.5", map[int64]bool{a: true, b: true}, 0)
	var ue *UnavailableError
	if !errors.As(err, &ue) || ue.Busy || !ue.RetryAt.IsZero() {
		t.Fatalf("全被排除时应返回空的 UnavailableError，实际 %v", err)
	}
}

// 瞬时限流连续次数：累加，成功清零，隔太久从头算。
func TestRateLimitStrikes(t *testing.T) {
	f := newFixture(t)
	for want := 1; want <= 3; want++ {
		if got := f.pool.NoteRateLimit(7); got != want {
			t.Fatalf("第 %d 次应返回 %d，实际 %d", want, want, got)
		}
	}
	f.pool.NoteSuccess(7, 0)
	if got := f.pool.NoteRateLimit(7); got != 1 {
		t.Fatalf("成功后应从 1 算，实际 %d", got)
	}
	f.pool.strikes[7] = strike{count: 5, last: time.Now().Add(-strikeReset - time.Second)}
	if got := f.pool.NoteRateLimit(7); got != 1 {
		t.Fatalf("隔太久应从 1 算，实际 %d", got)
	}
}

// 会话粘性：优先账号能接就一直选它；不能接时换别的账号，Affinity 记下原因。
func TestPreferAccount(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "claude-haiku-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-haiku-4.5")
	f.reload()
	sel := func(prefer int64, exclude map[int64]bool) *Lease {
		t.Helper()
		l, err := f.pool.Select(nil, "claude-haiku-4.5", exclude, prefer)
		if err != nil {
			t.Fatal(err)
		}
		l.Release()
		return l
	}
	for range 4 {
		if l := sel(b, nil); l.Account.ID != b || l.Affinity != AffinityHit {
			t.Fatalf("prefer b: %d %q", l.Account.ID, l.Affinity)
		}
	}
	if l := sel(0, nil); l.Affinity != "" {
		t.Fatalf("no prefer: %q", l.Affinity)
	}
	if l := sel(b, map[int64]bool{b: true}); l.Account.ID != a || l.Affinity != AffinityFailed {
		t.Fatalf("failed: %d %q", l.Account.ID, l.Affinity)
	}
	if l := sel(999, nil); l.Affinity != AffinityUnavailable {
		t.Fatalf("unknown account: %q", l.Affinity)
	}

	f.cooldown(b, "claude-haiku-4.5", time.Minute)
	if l := sel(b, nil); l.Account.ID != a || l.Affinity != AffinityCooldown {
		t.Fatalf("cooldown: %d %q", l.Account.ID, l.Affinity)
	}
	f.reload()
	f.pool.cooldowns = map[cooldownKey]cooldown{}

	f.pool.SetDefaultConcurrency(UniformConcurrency(1))
	held, err := f.pool.Select(nil, "claude-haiku-4.5", map[int64]bool{a: true}, 0)
	if err != nil || held.Account.ID != b {
		t.Fatalf("hold b: %v", err)
	}
	if l := sel(b, nil); l.Account.ID != a || l.Affinity != AffinityBusy {
		t.Fatalf("busy: %d %q", l.Account.ID, l.Affinity)
	}
	held.Release()
	f.pool.SetDefaultConcurrency(UniformConcurrency(DefaultOtherConcurrency))

	f.pool.SetLowQuota(0.1)
	f.setLeft(b, 0.05)
	f.setLeft(a, 0.8)
	if l := sel(b, nil); l.Account.ID != a || l.Affinity != AffinityLowQuota {
		t.Fatalf("low quota: %d %q", l.Account.ID, l.Affinity)
	}
	f.setLeft(a, 0.05)
	if l := sel(b, nil); l.Account.ID != b || l.Affinity != AffinityHit {
		t.Fatalf("all low quota keeps preferred: %d %q", l.Account.ID, l.Affinity)
	}

	f.pool.Pause(b, time.Now().Add(time.Minute))
	if l := sel(b, nil); l.Account.ID != a || l.Affinity != AffinityPaused {
		t.Fatalf("paused: %d %q", l.Account.ID, l.Affinity)
	}
}

// Key 限定分组：只在这些分组的账号里选号、列模型、查模型；范围里没有可调度账号时是 ErrNoAccount，
// 有账号但都不支持该模型时是 ErrModelNotFound；未分组的账号只在不限时能用；绑定的账号不在范围里时不算能恢复。
func TestSelectScope(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.addAccount("a@example.com", "enabled", "claude-sonnet-4.5")
	b := f.addAccount("b@example.com", "enabled", "claude-sonnet-4.5", "claude-opus-4.5")
	c := f.addAccount("c@example.com", "enabled", "claude-sonnet-4.5") // 未分组
	g1, _ := f.store.CreateAccountGroup(ctx, "g1")
	g2, _ := f.store.CreateAccountGroup(ctx, "g2")
	empty, _ := f.store.CreateAccountGroup(ctx, "empty")
	if _, err := f.store.SetAccountsGroup(ctx, []int64{a}, g1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetAccountsGroup(ctx, []int64{b}, g2.ID); err != nil {
		t.Fatal(err)
	}
	f.reload()

	selectIn := func(scope Scope, model string, n int) map[int64]int {
		t.Helper()
		got := map[int64]int{}
		for range n {
			l, err := f.pool.Select(scope, model, nil, 0)
			if err != nil {
				t.Fatalf("scope %v select %s: %v", scope, model, err)
			}
			l.Release()
			got[l.Account.ID]++
		}
		return got
	}
	if got := selectIn(Scope{g1.ID}, "claude-sonnet-4.5", 3); len(got) != 1 || got[a] != 3 {
		t.Fatalf("限定 g1 应只选 %d，实际 %v", a, got)
	}
	if got := selectIn(Scope{g1.ID, g2.ID}, "claude-sonnet-4.5", 4); len(got) != 2 || got[c] != 0 {
		t.Fatalf("限定 g1、g2 应在 %d、%d 之间轮询，不用未分组的 %d，实际 %v", a, b, c, got)
	}
	if got := selectIn(nil, "claude-sonnet-4.5", 6); len(got) != 3 {
		t.Fatalf("不限时三个账号都能选，实际 %v", got)
	}
	if _, err := f.pool.Select(Scope{empty.ID}, "claude-sonnet-4.5", nil, 0); err != ErrNoAccount {
		t.Fatalf("分组里没有账号应返回 ErrNoAccount，实际 %v", err)
	}
	if _, err := f.pool.Select(Scope{g1.ID}, "claude-opus-4.5", nil, 0); err != ErrModelNotFound {
		t.Fatalf("分组里的账号不支持该模型应返回 ErrModelNotFound，实际 %v", err)
	}

	ids := func(models []upstream.Model) []string {
		out := []string{}
		for _, m := range models {
			out = append(out, m.ID)
		}
		return out
	}
	if got := ids(f.pool.Models(Scope{g1.ID})); len(got) != 1 || got[0] != "claude-sonnet-4.5" {
		t.Fatalf("限定 g1 时模型列表只有 g1 账号的模型，实际 %v", got)
	}
	if got := ids(f.pool.Models(nil)); len(got) != 2 {
		t.Fatalf("不限时模型列表是整个号池的，实际 %v", got)
	}
	if _, ok := f.pool.Lookup(Scope{g1.ID}, "claude-opus-4.5"); ok {
		t.Fatal("限定 g1 时查不到 g2 才有的模型")
	}
	if _, ok := f.pool.Lookup(Scope{g2.ID}, "claude-opus-4.5"); !ok {
		t.Fatal("限定 g2 时应能查到 claude-opus-4.5")
	}
	if f.pool.Recoverable(Scope{g1.ID}, b, "claude-sonnet-4.5", HoldWindow) {
		t.Fatal("不在范围里的账号不算能恢复")
	}
	if !f.pool.Recoverable(Scope{g2.ID}, b, "claude-sonnet-4.5", HoldWindow) {
		t.Fatal("范围里正常的账号应算能恢复")
	}
}

// 选号要求带 Accept 时不看模型目录（图片模型不在目录里），只选它放行的账号；冷却仍按账号 × 请求的模型。
func TestAcquireForAccept(t *testing.T) {
	f := newFixture(t)
	a := f.addAccount("a@example.com", "enabled", "gpt-5")
	b := f.addAccount("b@example.com", "enabled", "gpt-5")
	f.reload()
	ctx := context.Background()
	onlyB := Need{Model: "gpt-image-2", Accept: func(x *Account) bool { return x.ID == b }}
	lease, err := f.pool.AcquireFor(ctx, nil, onlyB, nil, a, false, 0)
	if err != nil || lease.Account.ID != b || lease.Model != "gpt-image-2" {
		t.Fatalf("应选 %d、模型原样，实际 %+v %v", b, lease, err)
	}
	lease.Release()
	none := Need{Model: "gpt-image-2", Accept: func(*Account) bool { return false }}
	if _, err := f.pool.AcquireFor(ctx, nil, none, nil, 0, false, 0); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("都接不了时应返回 ErrModelNotFound，实际 %v", err)
	}
	f.cooldown(b, "gpt-image-2", time.Minute)
	if _, err := f.pool.AcquireFor(ctx, nil, onlyB, nil, 0, false, 0); err == nil || errors.Is(err, ErrModelNotFound) {
		t.Fatalf("冷却中应不可用，实际 %v", err)
	}
	if !f.pool.RecoverableFor(nil, b, onlyB, 2*time.Minute) || f.pool.RecoverableFor(nil, a, onlyB, time.Hour) {
		t.Fatal("RecoverableFor 应按 Accept 和冷却判断")
	}
}
