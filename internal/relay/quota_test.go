package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/store"
)

func TestRefreshQuotas(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	e.up.SetCatalog("a", "m1", "m2", "m3")
	e.up.SetUsage("a", mockupstream.Usage{Title: "KIRO PRO+", Used: 40, Limit: 100})
	id := e.ids["a"]

	// 撞了额度耗尽的冷却，随后查到的额度还有剩余，冷却提前解除。
	e.relay.pool.Cooldown(ctx, id, time.Now().Add(2*time.Hour), string(kiro.KindQuotaExhausted), "m1")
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
	if models := kiro.UnmarshalModels(a.ModelsJSON); len(models) != 3 {
		t.Fatalf("models not refreshed: %+v", models)
	}
	u := kiro.ParseUsageLimits(a.SubscriptionJSON)
	if cr, ok := u.Credits(time.Now()); !ok || cr.Used != 40 || cr.Limit != 100 || u.Subscription() != "KIRO PRO+" {
		t.Fatalf("usage not saved: %+v", a.SubscriptionJSON)
	}
	if a.ModelsRefreshedAt == 0 || a.SubscriptionCheckedAt == 0 {
		t.Fatalf("refresh times not set: %d %d", a.ModelsRefreshedAt, a.SubscriptionCheckedAt)
	}
	if cds := e.relay.Cooldowns()[id]; len(cds) != 0 {
		t.Fatalf("quota cooldown not cleared: %+v", cds)
	}
	// 号池已重新加载，选号能看到新额度和档次。
	acc := e.relay.pool.Accounts()[0]
	if left, ok := acc.QuotaLeft(); !ok || left != 0.6 || acc.Tier() != "ultra" {
		t.Fatalf("pool not reloaded: %v %v %q", left, ok, acc.Tier())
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
	e.up.FailControl("a", mockupstream.InvalidKey)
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
	e.setCatalog("a", sonnet)
	e.up.SetCatalog("a", sonnet, "m1")

	// 没有账号的目录里有请求的模型：先刷新目录。
	if _, ok := e.relay.LookupModel(ctx, nil, "m1"); !ok {
		t.Fatal("刷新目录后应能找到 m1")
	}
	accounts := e.relay.pool.Accounts()
	if len(accounts) != 1 || accounts[0].ProxyURL == "" {
		t.Fatalf("账号应绑着代理：%+v", accounts)
	}
	_, _ = e.relay.refreshAccountQuota(ctx, accounts[0], true, true)
	if _, _, _, err := e.generate("m1", false); err != nil {
		t.Fatal(err)
	}

	_, control := e.up.Calls("a")
	mu.Lock()
	defer mu.Unlock()
	if viaProxy["/ListAvailableModels"]+viaProxy["/getUsageLimits"] != control || viaProxy["/getUsageLimits"] != 1 {
		t.Fatalf("控制面请求应全部经代理：共 %d 次，经代理 %v", control, viaProxy)
	}
	if viaProxy["/"] != 1 {
		t.Fatalf("生成请求应经代理：%v", viaProxy)
	}
}

// 刷新模型目录时各账号并发拉取：发起请求的客户端在等，逐个拉取时账号一多就超时。
func TestRefreshCatalogsInParallel(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b", "c", "d")
	for _, k := range []string{"a", "b", "c", "d"} {
		e.setCatalog(k, sonnet)
		e.up.SetCatalog(k, sonnet, "m1")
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
