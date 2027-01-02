package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

func TestRefreshQuotas(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	e.up.SetCatalog("a", "m1", "m2", "m3")
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Millisecond)
	e.up.SetQuota("a", mockupstream.Window{Name: "5 小时", Remaining: 0.6, Reset: reset, Period: 5 * time.Hour})
	e.up.SetPlan("a", mockupstream.Plan{Name: "Mock Max", Tier: mockupstream.PlanMax})
	id := e.ids["a"]

	// 撞了额度耗尽的冷却，随后查到的额度还有剩余，冷却提前解除。
	e.relay.pool.Cooldown(ctx, id, time.Now().Add(2*time.Hour), string(upstream.KindQuotaExhausted), "m1")
	time.Sleep(5 * time.Millisecond)

	task := ops.NewTasks().Add("quota_refresh")
	q := newQuotaRefresher()
	q.task = task
	e.relay.refreshQuotas(ctx, q)
	if _, control := e.up.Calls("a"); control != 2 {
		t.Fatalf("应查一次额度、一次目录，实际 %d 次", control)
	}
	if v := task.View(); v.Runs != 1 || v.Streak != 0 || v.LastNote != "刷新 1 个账号" || v.LastOKAt == 0 {
		t.Fatalf("task after refresh: %+v", v)
	}
	a, err := e.store.GetAccount(ctx, e.enc, id)
	if err != nil {
		t.Fatal(err)
	}
	if models := upstream.UnmarshalModels(a.ModelsJSON); len(models) != 3 || models[0].ID != "m1" {
		t.Fatalf("models not refreshed: %+v", models)
	}
	q0 := upstream.UnmarshalQuota(a.QuotaJSON)
	if len(q0) != 1 || q0[0].Remaining != 0.6 || !q0[0].Reset.Equal(reset) || a.Plan != "Mock Max" || a.Tier != mockupstream.PlanMax {
		t.Fatalf("quota not saved: %s %q %q", a.QuotaJSON, a.Plan, a.Tier)
	}
	if a.ModelsRefreshedAt == 0 || a.QuotaRefreshedAt == 0 {
		t.Fatalf("refresh times not set: %d %d", a.ModelsRefreshedAt, a.QuotaRefreshedAt)
	}
	if cds := e.relay.Cooldowns()[id]; len(cds) != 0 {
		t.Fatalf("quota cooldown not cleared: %+v", cds)
	}
	// 号池已重新加载，选号能看到新额度和档次。
	acc := e.relay.pool.Accounts()[0]
	if left, ok := acc.QuotaLeft("m1"); !ok || left != 0.6 || acc.Tier != mockupstream.PlanMax || e.relay.pool.Limit(acc) != 10 {
		t.Fatalf("pool not reloaded: %v %v %q", left, ok, acc.Tier)
	}

	// 没到间隔不再请求上游。
	e.relay.refreshQuotas(ctx, q)
	if _, control := e.up.Calls("a"); control != 2 {
		t.Fatalf("refreshed again before interval: %d", control)
	}

	// 间隔设为 0 时关闭。
	p := e.relay.Policy()
	p.QuotaRefresh = 0
	e.relay.SetPolicy(p)
	e.relay.refreshQuotas(ctx, newQuotaRefresher())
	if _, control := e.up.Calls("a"); control != 2 {
		t.Fatalf("refreshed while disabled: %d", control)
	}
}

// 查额度失败也记下尝试时间，等满一个间隔再试；运维页的任务记失败。
func TestRefreshQuotasFailureWaitsInterval(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	e.up.FailControl("a", http.StatusInternalServerError)
	task := ops.NewTasks().Add("quota_refresh")
	q := newQuotaRefresher()
	q.task = task
	e.relay.refreshQuotas(ctx, q)
	if q.usage[e.ids["a"]].IsZero() {
		t.Fatal("failed attempt not recorded")
	}
	if v := task.View(); v.Runs != 1 || v.Streak != 1 || !strings.Contains(v.LastError, "失败") {
		t.Fatalf("task after failure: %+v", v)
	}
	if a, err := e.store.GetAccount(ctx, e.enc, e.ids["a"]); err != nil || a.Status != store.StatusEnabled {
		t.Fatalf("上游出错不应停用账号：%+v %v", a, err)
	}
}

// 后台刷新时上游明确拒绝：凭据失效的马上停用并告警，不等请求撞上；发现账号被封时照样停用、按设置暂停全池，这一轮剩下的
// 账号不再碰上游。
func TestRefreshQuotasDisablesRefused(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b", "c")
	events := e.collectEvents()
	e.enableTOSPause(time.Hour)
	e.up.FailControl("a", mockupstream.InvalidToken)
	e.up.FailControl("b", mockupstream.Banned)
	e.relay.refreshQuotas(ctx, newQuotaRefresher())

	for key, reason := range map[string]string{"a": ReasonUnauthorized, "b": ReasonSuspended} {
		if a, err := e.store.GetAccount(ctx, e.enc, e.ids[key]); err != nil || a.Status != store.StatusDisabled || a.DisabledReason != reason {
			t.Fatalf("账号 %s 应以 %q 停用：%+v %v", key, reason, a, err)
		}
	}
	if ev := events.of(EventTokenInvalid); len(ev) != 1 || ev[0].AccountID != e.ids["a"] {
		t.Fatalf("应发一次凭据失效：%+v", ev)
	}
	if ev := events.of(EventAccountBanned); len(ev) != 1 || ev[0].AccountID != e.ids["b"] || e.relay.PoolPause() == nil {
		t.Fatalf("应发一次封禁并暂停号池：%+v", ev)
	}
	if _, control := e.up.Calls("c"); control != 0 {
		t.Fatalf("全池暂停后不应再碰上游，实际 %d 次", control)
	}
	if accounts := e.relay.pool.Accounts(); len(accounts) != 1 || accounts[0].ID != e.ids["c"] {
		t.Fatalf("停用的账号应离开号池：%d 个", len(accounts))
	}
}

// healingUpstream 强制刷新令牌时调用 heal：模拟缓存的令牌作废、刷新后恢复正常。
type healingUpstream struct {
	*mockupstream.Adapter
	heal func()
}

func (u healingUpstream) Token(ctx context.Context, hc *http.Client, acc upstream.Account, force bool) (upstream.Token, error) {
	if force {
		u.heal()
	}
	return u.Adapter.Token(ctx, hc, acc, false)
}

// 查额度时上游拒绝了缓存的令牌：先强制刷新再查一次，成功就不停用。
func TestRefreshQuotaReauthorizes(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	events := e.collectEvents()
	e.relay.up = healingUpstream{Adapter: &mockupstream.Adapter{Base: e.base}, heal: func() { e.up.FailControl("a", 0) }}
	e.up.FailControl("a", mockupstream.InvalidToken)
	if changed, err := e.relay.refreshAccountQuota(ctx, e.relay.pool.Accounts()[0], upstream.PartQuota); err != nil || !changed {
		t.Fatalf("刷新令牌后应查到额度：%v %v", changed, err)
	}
	if a, err := e.store.GetAccount(ctx, e.enc, e.ids["a"]); err != nil || a.Status != store.StatusEnabled || len(events.of(EventTokenInvalid)) != 0 {
		t.Fatalf("不应停用账号：%+v %v", a, err)
	}
}

// 一轮刷新里排在后面的账号，轮到时可能已经重新授权：用旧凭据查被拒不停用它。
func TestRefreshQuotaKeepsReauthorized(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	stale := e.relay.pool.Accounts()[0]
	if err := e.store.SetAccountCredential(ctx, e.enc, e.ids["a"], "a2"); err != nil {
		t.Fatal(err)
	}
	if err := e.relay.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	e.up.FailControl("a", mockupstream.InvalidToken)
	if _, err := e.relay.refreshAccountQuota(ctx, stale, upstream.PartQuota); err == nil {
		t.Fatal("旧凭据应查不到额度")
	}
	if a, err := e.store.GetAccount(ctx, e.enc, e.ids["a"]); err != nil || a.Status != store.StatusEnabled {
		t.Fatalf("换了凭据的账号不应停用：%+v %v", a, err)
	}
}

// 用过的额度窗口过了重置时间（且过了 resetGrace）、上次查询在重置之前时重查；没用过的窗口、查询已在重置之后、
// 还没过宽限时不查。
func TestResetPassed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	last := now.Add(-10 * time.Minute)
	win := func(rem float64, reset time.Time) []upstream.QuotaWindow {
		return []upstream.QuotaWindow{{Name: "每周", Remaining: 1}, {Name: "5 小时", Remaining: rem, Reset: reset}}
	}
	cases := []struct {
		name      string
		windows   []upstream.QuotaWindow
		attempted time.Time
		want      bool
	}{
		{"用完的窗口重置了", win(0, now.Add(-2*time.Minute)), time.Time{}, true},
		{"用了一部分的窗口重置了", win(0.4, now.Add(-2*time.Minute)), time.Time{}, true},
		{"还在宽限内", win(0, now.Add(-30*time.Second)), time.Time{}, false},
		{"还没到重置", win(0, now.Add(time.Hour)), time.Time{}, false},
		{"没用过的窗口", win(1, now.Add(-2*time.Minute)), time.Time{}, false},
		{"不知道重置时间", win(0, time.Time{}), time.Time{}, false},
		{"上次查询在重置之后", win(0, now.Add(-20*time.Minute)), time.Time{}, false},
		{"重置后已经试过", win(0, now.Add(-2*time.Minute)), now.Add(-time.Minute), false},
	}
	for _, c := range cases {
		if got := resetPassed(now, c.windows, last.UnixMilli(), c.attempted); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStagger(t *testing.T) {
	interval := 15 * time.Minute
	seen := map[time.Duration]bool{}
	for id := int64(1); id <= 20; id++ {
		d := stagger(interval, id)
		if d < interval*9/10 || d > interval*11/10 {
			t.Fatalf("stagger(%d) = %v out of ±10%%", id, d)
		}
		if stagger(interval, id) != d {
			t.Fatal("stagger not deterministic")
		}
		seen[d] = true
	}
	if len(seen) < 15 {
		t.Fatalf("stagger not spread: %d distinct of 20", len(seen))
	}
}

// 绑了代理的账号，控制面请求（刷新模型目录、后台刷新额度）也都经代理出网，不从本机直连上游。
func TestControlPlaneUsesAccountProxy(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	var mu sync.Mutex
	viaProxy := map[string]int{}
	// 普通 HTTP 代理：请求行是完整地址，这里计数后直接交给模拟上游处理。
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		viaProxy[r.URL.Path]++
		mu.Unlock()
		e.up.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	p := &store.Proxy{Name: "p", URL: proxy.URL}
	if err := e.store.CreateProxy(ctx, e.enc, p); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetAccountsProxy(ctx, map[int64]int64{e.ids["a"]: p.ID}); err != nil {
		t.Fatal(err)
	}
	e.setCatalog("a", standard)
	e.up.SetCatalog("a", standard, "m1")

	// 没有账号的目录里有请求的模型：先刷新目录。
	if _, ok := e.relay.LookupModel(ctx, nil, "m1"); !ok {
		t.Fatal("刷新目录后应能找到 m1")
	}
	accounts := e.relay.pool.Accounts()
	if len(accounts) != 1 || accounts[0].ProxyURL == "" {
		t.Fatalf("账号应绑着代理：%+v", accounts)
	}
	_, _ = e.relay.refreshAccountQuota(ctx, accounts[0], upstream.PartModels|upstream.PartQuota)
	if _, _, _, err := e.generate("m1", false); err != nil {
		t.Fatal(err)
	}

	_, control := e.up.Calls("a")
	mu.Lock()
	defer mu.Unlock()
	if viaProxy["/v1/models"]+viaProxy["/v1/quota"] != control || viaProxy["/v1/quota"] != 1 {
		t.Fatalf("控制面请求应全部经代理：共 %d 次，经代理 %v", control, viaProxy)
	}
	if viaProxy["/v1/responses"] != 1 {
		t.Fatalf("生成请求应经代理：%v", viaProxy)
	}
}

// 刷新模型目录时各账号并发拉取：发起请求的客户端在等，逐个拉取时账号一多就超时。
func TestRefreshCatalogsInParallel(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b", "c", "d")
	for _, k := range []string{"a", "b", "c", "d"} {
		e.setCatalog(k, standard)
		e.up.SetCatalog(k, standard, "m1")
	}
	e.up.ControlDelay = 300 * time.Millisecond
	start := time.Now()
	if _, ok := e.relay.LookupModel(ctx, nil, "m1"); !ok {
		t.Fatal("刷新目录后应能找到 m1")
	}
	if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
		t.Fatalf("4 个账号各要 300ms，并发拉取应远小于逐个的 1.2s，实际 %s", elapsed)
	}
	for _, a := range e.relay.pool.Accounts() {
		if _, ok := a.Model("m1"); !ok {
			t.Fatalf("账号 %d 的目录应已更新", a.ID)
		}
	}
}

// 刷新记下订阅到期时间；启用的账号从付费套餐降成 Free 时报一次订阅过期，之后不再报。
func TestRefreshPlanExpiry(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	events := e.collectEvents()
	id := e.ids["a"]
	expires := time.Now().Add(72 * time.Hour).Truncate(time.Millisecond)
	e.up.SetPlan("a", mockupstream.Plan{Name: "Mock Plus", Tier: mockupstream.PlanPro, Expires: expires})
	refresh := func() {
		t.Helper()
		a, err := e.store.GetAccount(ctx, e.enc, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.relay.refreshAccountQuota(ctx, &pool.Account{Account: a}, upstream.PartQuota); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	a, _ := e.store.GetAccount(ctx, e.enc, id)
	if a.Tier != mockupstream.PlanPro || a.PlanExpiresAt != expires.UnixMilli() {
		t.Fatalf("after refresh: tier %q expires %d", a.Tier, a.PlanExpiresAt)
	}
	if got := events.of(EventPlanExpired); len(got) != 0 {
		t.Fatalf("no downgrade yet, got %+v", got)
	}

	// 降成 Free，上游不再给到期时间：库里留着原来的，事件带上它。
	e.up.SetPlan("a", mockupstream.Plan{Name: "Mock Free", Tier: upstream.TierFree})
	refresh()
	a, _ = e.store.GetAccount(ctx, e.enc, id)
	if a.Tier != upstream.TierFree || a.PlanExpiresAt != expires.UnixMilli() {
		t.Fatalf("after downgrade: tier %q expires %d", a.Tier, a.PlanExpiresAt)
	}
	got := events.of(EventPlanExpired)
	if len(got) != 1 || got[0].AccountID != id || got[0].Plan != "Mock Plus" || !got[0].Until.Equal(expires) {
		t.Fatalf("plan expired events: %+v", got)
	}
	refresh()
	if got := events.of(EventPlanExpired); len(got) != 1 {
		t.Fatalf("reported again: %+v", got)
	}

	// 停用的账号降级不报。
	e.up.SetPlan("a", mockupstream.Plan{Name: "Mock Plus", Tier: mockupstream.PlanPro})
	refresh()
	if err := e.store.SetAccountStatus(ctx, id, store.StatusDisabled, ""); err != nil {
		t.Fatal(err)
	}
	e.up.SetPlan("a", mockupstream.Plan{Name: "Mock Free", Tier: upstream.TierFree})
	refresh()
	if got := events.of(EventPlanExpired); len(got) != 1 {
		t.Fatalf("disabled account reported: %+v", got)
	}
}
