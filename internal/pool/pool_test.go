package pool

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/store"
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
	catalog := make([]kiro.ModelInfo, 0, len(models))
	for _, m := range models {
		catalog = append(catalog, kiro.ModelInfo{ID: m})
	}
	a := &store.Account{
		Email:      email,
		APIKey:     "ksk_" + email,
		MachineID:  kiro.MachineID("ksk_" + email),
		Status:     status,
		ModelsJSON: kiro.MarshalModels(catalog),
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

// setUsage 写入账号的额度快照（订阅名、已用和总 credit、重置时间），并重新加载。
func (f *fixture) setUsage(id int64, title string, used, limit float64, reset time.Time) {
	f.t.Helper()
	raw := fmt.Sprintf(`{"subscriptionInfo":{"subscriptionTitle":%q},"nextDateReset":%d,
		"usageBreakdownList":[{"resourceType":"CREDIT","currentUsageWithPrecision":%g,"usageLimitWithPrecision":%g}]}`,
		title, reset.Unix(), used, limit)
	if err := f.store.SetAccountSubscription(context.Background(), id, raw); err != nil {
		f.t.Fatalf("set subscription: %v", err)
	}
	f.reload()
}

// 订阅名归档：FREE 归免费，PRO+、PRO MAX、POWER 归高档，其余付费的归 Pro，空的认不出。
func TestPlanTier(t *testing.T) {
	for title, want := range map[string]string{"KIRO FREE": TierFree, "KIRO PRO": TierPro, "KIRO PRO+": TierUltra,
		"KIRO PRO MAX": TierUltra, "KIRO POWER": TierUltra, "Q Developer Pro": TierPro, "": ""} {
		if got := PlanTier(title); got != want {
			t.Errorf("%q → %q，想要 %q", title, got, want)
		}
	}
}

// 并发上限按账号的套餐档次取默认值，还没查过额度的按 Pro；账号单独设了上限时用它。
func TestLimitByTier(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ids := map[string]int64{}
	for name, title := range map[string]string{"free": "KIRO FREE", "pro": "KIRO PRO", "power": "KIRO POWER"} {
		ids[name] = f.addAccount(name+"@example.com", store.StatusEnabled, "m")
		f.setUsage(ids[name], title, 0, 100, time.Now().Add(time.Hour))
	}
	ids["unknown"] = f.addAccount("unknown@example.com", store.StatusEnabled, "m")
	f.pool.SetDefaultConcurrency(TierConcurrency{Free: 2, Pro: 6, Ultra: 12})
	f.reload()
	limits := map[int64]int{}
	for _, a := range f.pool.Accounts() {
		limits[a.ID] = f.pool.Limit(a)
	}
	for name, want := range map[string]int{"free": 2, "pro": 6, "power": 12, "unknown": 6} {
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

// setLeft 把账号剩余 credit 的比例设成 left（总额 100，重置在 10 天后）。
func (f *fixture) setLeft(id int64, left float64) {
	f.t.Helper()
	f.setUsage(id, "KIRO PRO", 100*(1-left), 100, time.Now().Add(240*time.Hour))
}
