package pool

import (
	"context"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

type fixture struct {
	t     *testing.T
	store *store.Store
	enc   *cryptox.Cipher
	pool  *Pool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	enc, err := cryptox.New([]byte("test-key-material"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	return &fixture{t: t, store: st, enc: enc, pool: New(st, enc)}
}

// addAccount 入库一个账号；models 为空表示目录未知。
func (f *fixture) addAccount(email, status string, models ...string) int64 {
	f.t.Helper()
	catalog := make([]upstream.Model, 0, len(models))
	for _, m := range models {
		catalog = append(catalog, upstream.Model{ID: m})
	}
	a := &store.Account{
		Email:      email,
		Identity:   "tok_" + email,
		Credential: "tok_" + email,
		Status:     status,
		ModelsJSON: upstream.MarshalModels(catalog),
	}
	if err := f.store.CreateAccount(context.Background(), f.enc, a); err != nil {
		f.t.Fatalf("create account: %v", err)
	}
	return a.ID
}

func (f *fixture) reload() {
	f.t.Helper()
	if err := f.pool.Reload(context.Background()); err != nil {
		f.t.Fatalf("reload: %v", err)
	}
}

// pick 选一次号并立即归还名额，返回账号 ID 和解析出的模型。
func (f *fixture) pick(model string) (int64, string, error) {
	f.t.Helper()
	lease, err := f.pool.Select(nil, model, nil, 0)
	if err != nil {
		return 0, "", err
	}
	lease.Release()
	return lease.Account.ID, lease.Model, nil
}

// selectIDs 连续选号 n 次，返回选中的账号 ID 次数。
func (f *fixture) selectIDs(model string, n int) map[int64]int {
	f.t.Helper()
	got := map[int64]int{}
	for i := 0; i < n; i++ {
		id, _, err := f.pick(model)
		if err != nil {
			f.t.Fatalf("select %s: %v", model, err)
		}
		got[id]++
	}
	return got
}

func (f *fixture) cooldown(id int64, model string, d time.Duration) {
	f.pool.Cooldown(context.Background(), id, time.Now().Add(d), "rate_limit", model)
}

// setQuota 写入账号的套餐档次和一个不限模型的额度窗口（剩余比例 left、重置时间），并重新加载。
func (f *fixture) setQuota(id int64, tier string, left float64, reset time.Time) {
	f.t.Helper()
	f.setWindows(id, tier, upstream.QuotaWindow{Name: "5 小时", Remaining: left, Reset: reset, Period: 5 * time.Hour})
}

// setWindows 写入账号的套餐档次和额度窗口，并重新加载。
func (f *fixture) setWindows(id int64, tier string, windows ...upstream.QuotaWindow) {
	f.t.Helper()
	snap := store.AccountSnapshot{Tier: tier, QuotaJSON: upstream.MarshalQuota(windows)}
	if err := f.store.UpdateAccountSnapshot(context.Background(), id, snap, false); err != nil {
		f.t.Fatalf("set quota: %v", err)
	}
	f.reload()
}

// 并发上限按账号的套餐取默认值，没列到的套餐和还没查过额度的按其他套餐；账号单独设了上限时用它。
func TestLimitByPlan(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ids := map[string]int64{}
	for name, tier := range map[string]string{"free": upstream.TierFree, "plus": "plus", "pro": "pro", "gone": "gone"} {
		ids[name] = f.addAccount(name+"@example.com", store.StatusEnabled, "m")
		f.setQuota(ids[name], tier, 1, time.Now().Add(time.Hour))
	}
	ids["unknown"] = f.addAccount("unknown@example.com", store.StatusEnabled, "m")
	plans := []upstream.Plan{{ID: upstream.TierFree, Concurrency: 2}, {ID: "plus", Concurrency: 5}, {ID: "pro", Concurrency: 10}}
	f.pool.SetDefaultConcurrency(PlanConcurrency(plans, Concurrency{Plans: map[string]int{"plus": 7, "gone": 30}, Other: 6}))
	f.reload()
	limits := map[int64]int{}
	for _, a := range f.pool.Accounts() {
		limits[a.ID] = f.pool.Limit(a)
	}
	for name, want := range map[string]int{"free": 2, "plus": 7, "pro": 10, "gone": 6, "unknown": 6} {
		if got := limits[ids[name]]; got != want {
			t.Errorf("%s 账号的上限应为 %d，实际 %d", name, want, got)
		}
	}

	if err := f.store.SetAccountMaxConcurrency(ctx, ids["free"], 9); err != nil {
		t.Fatal(err)
	}
	f.reload()
	for _, a := range f.pool.Accounts() {
		if a.ID == ids["free"] && f.pool.Limit(a) != 9 {
			t.Fatalf("单独设置的上限应优先：%d", f.pool.Limit(a))
		}
	}
}

// setLeft 把账号剩余额度的比例设成 left（重置在 10 天后）。
func (f *fixture) setLeft(id int64, left float64) {
	f.t.Helper()
	f.setQuota(id, "pro", left, time.Now().Add(240*time.Hour))
}
