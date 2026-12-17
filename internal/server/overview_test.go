package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

func TestPercentile(t *testing.T) {
	if percentile(nil, 50) != nil {
		t.Fatal("no samples should give nil")
	}
	vals := make([]int64, 100)
	for i := range vals {
		vals[i] = int64(100 - i) // 乱序：100..1
	}
	for p, want := range map[int]int64{50: 50, 95: 95, 100: 100, 1: 1} {
		if got := percentile(vals, p); got == nil || *got != want {
			t.Errorf("p%d = %v, want %d", p, got, want)
		}
	}
	if got := percentile([]int64{7}, 95); *got != 7 {
		t.Fatalf("single sample p95 = %d", *got)
	}
}

// 请求健康：成功、上游错误、本地错误（网关、网络）、调用方造成的（不算进可用率）各归各类；没有分类的老失败算上游。
func TestHealthBuckets(t *testing.T) {
	const since = 1000
	step := healthBucket.Milliseconds()
	got := healthBuckets(since, []store.HealthCount{
		{Bucket: since, OK: true, Count: 5},
		{Bucket: since, Kind: "rate_limit", Count: 1},
		{Bucket: since, Kind: "client_error", Count: 2},
		{Bucket: since, Kind: "canceled", Count: 1},
		{Bucket: since + step, Kind: "no_account", Count: 1},
		{Bucket: since + step, Kind: "proxy", Count: 1},
		{Bucket: since + step, Kind: "", Count: 1},
		{Bucket: since + 200*step, OK: true, Count: 9}, // 超出 24 小时
	}, new(relay.Relay).FailureSource)
	if len(got) != 96 || got[95].Start != since+95*step {
		t.Fatalf("buckets = %d, last start %d", len(got), got[len(got)-1].Start)
	}
	if want := (healthBucketView{Start: since, Success: 5, Upstream: 1, Caller: 3}); got[0] != want {
		t.Fatalf("bucket 0 = %+v", got[0])
	}
	if want := (healthBucketView{Start: since + step, Upstream: 1, Local: 2}); got[1] != want {
		t.Fatalf("bucket 1 = %+v", got[1])
	}
}

// 概览接口：今日、昨日同时段、总计（含清理掉的）、按账号的用量带名称、号池状态、每小时耗时分位数。
func TestOverviewDetails(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)
	ctx := context.Background()
	accounts, err := st.ListAccounts(ctx, svc.enc)
	if err != nil || len(accounts) != 1 {
		t.Fatalf("accounts: %d %v", len(accounts), err)
	}
	acct := accounts[0]

	now := time.Now()
	since := now.Add(-2 * time.Hour).UnixMilli()
	day := (24 * time.Hour).Milliseconds()
	ms := func(v int64) *int64 { return &v }
	if err := st.InsertUsage(ctx,
		&store.UsageRecord{AccountID: acct.ID, APIKeyID: 1, StatusCode: 200, PromptTokens: 100, CachedTokens: ms(40), TotalTokens: 120,
			OutputTokens: 300, ThoughtsTokens: ms(300), CostNanos: ms(1000), FirstTokenMs: ms(800), LatencyMs: 2000, CreatedAt: since + 10},
		&store.UsageRecord{AccountID: acct.ID, APIKeyID: 1, StatusCode: 429, FirstTokenMs: ms(5000), CreatedAt: since + 20}, // 失败的不算首字
		&store.UsageRecord{AccountID: acct.ID, APIKeyID: 1, StatusCode: 200, OutputTokens: 10, FirstTokenMs: ms(401), LatencyMs: 900,
			CreatedAt: since + healthBucket.Milliseconds()}, // 输出太短，不算速率
		&store.UsageRecord{APIKeyID: 1, StatusCode: 200, TotalTokens: 3, CreatedAt: since - day + 5},                // 昨天同时段
		&store.UsageRecord{APIKeyID: 1, StatusCode: 200, TotalTokens: 3, CreatedAt: now.UnixMilli() - day + 60_000}, // 昨天，晚于同时段
		// 管理端发起的不算：账号检测失败、降智检测。
		&store.UsageRecord{AccountID: acct.ID, APIKeyID: 0, StatusCode: 500, CreatedAt: since + 30},
		&store.UsageRecord{AccountID: acct.ID, APIKeyID: -1, StatusCode: 200, TotalTokens: 500, FirstTokenMs: ms(9000),
			LatencyMs: 60_000, CreatedAt: since - day - 5},
	); err != nil {
		t.Fatal(err)
	}
	var ov overviewView
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/overview?since="+strconv.FormatInt(since, 10), nil, ""), &ov)
	if ov.Today.Requests != 3 || ov.Today.Successes != 2 || ov.Today.CachedTokens != 40 || ov.Today.CostNanos != 1000 {
		t.Fatalf("today = %+v", ov.Today)
	}
	if ov.Yesterday.Requests != 1 {
		t.Fatalf("yesterday (same window) = %+v", ov.Yesterday)
	}
	if ov.Totals.Requests != 5 || ov.Totals.Since != since-day+5 {
		t.Fatalf("totals = %+v", ov.Totals)
	}
	if len(ov.ByAccount) != 1 || ov.ByAccount[0].AccountID != acct.ID || ov.ByAccount[0].Name == "" || ov.ByAccount[0].Email != acct.Email ||
		ov.ByAccount[0].Requests != 3 || ov.ByAccount[0].Errors != 1 || ov.ByAccount[0].FirstTokenAvg == nil || *ov.ByAccount[0].FirstTokenAvg != 601 ||
		ov.ByAccount[0].RateAvg == nil || *ov.ByAccount[0].RateAvg != 500 {
		t.Fatalf("by account = %+v", ov.ByAccount)
	}
	if p := ov.Pool; p.Total != 1 || p.Available != 1 || p.Slots <= 0 || p.LimitMin != p.Slots || p.LimitMax != p.Slots {
		t.Fatalf("pool = %+v", p)
	}
	// 这一小时有两次成功：首字 800、401，总耗时 2000、900（最近秩法的 P50 取较小的）。
	if h := ov.Hourly[0]; h.FirstTokenP50 == nil || *h.FirstTokenP50 != 401 || h.FirstTokenP95 == nil || *h.FirstTokenP95 != 800 ||
		h.LatencyP50 == nil || *h.LatencyP50 != 900 || h.CachedTokens != 40 {
		t.Fatalf("hour 0 = %+v", h)
	}
	if b := ov.Health[0]; b.Success != 1 || b.Upstream != 1 || b.FirstTokenAvg == nil || *b.FirstTokenAvg != 800 ||
		b.RateAvg == nil || *b.RateAvg != 500 {
		t.Fatalf("health 0 = %+v", b)
	}
	if b := ov.Health[1]; b.FirstTokenAvg == nil || *b.FirstTokenAvg != 401 || b.RateAvg != nil || ov.Health[2].FirstTokenAvg != nil {
		t.Fatalf("health 1, 2 = %+v %+v", b, ov.Health[2])
	}
	// 今日平均首字：800 和 401 的平均四舍五入，失败和管理端发起的不算。
	if ov.FirstTokenAvg == nil || *ov.FirstTokenAvg != 601 {
		t.Fatalf("first token avg = %v", ov.FirstTokenAvg)
	}
	// 今日平均速率：只有第一条计入，（300 + 300）÷（2000 − 800）毫秒 = 500 Token/秒。
	if ov.RateAvg == nil || *ov.RateAvg != 500 {
		t.Fatalf("rate avg = %v", ov.RateAvg)
	}
	if m := ov.UsageByModel; len(m) != 1 || m[0].RateAvg == nil || *m[0].RateAvg != 500 || m[0].FirstTokenAvg == nil || *m[0].FirstTokenAvg != 601 {
		t.Fatalf("by model = %+v", m)
	}

	// 账号列表带状态，和概览一致。
	var list struct {
		Accounts []struct {
			State string `json:"state"`
		} `json:"accounts"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
	if len(list.Accounts) != 1 || list.Accounts[0].State != stateOK {
		t.Fatalf("account list state = %+v", list.Accounts)
	}

	// 停用账号后归到停用。
	if err := st.SetAccountStatus(ctx, acct.ID, store.StatusDisabled, "手动停用"); err != nil {
		t.Fatal(err)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/overview", nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	} else {
		var v overviewView
		decode(t, resp, &v)
		if v.Pool.Disabled != 1 || v.Pool.Available != 0 || v.Pool.Slots != 0 {
			t.Fatalf("pool after disable = %+v", v.Pool)
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
		if list.Accounts[0].State != statePending {
			t.Fatalf("disabled account state = %s", list.Accounts[0].State)
		}
	}
}

// 账号状态归类：停用 → 未同步 → 暂停 → 冷却 → 预热 → 可用，四类给账号页筛选。
func TestClassifyAccount(t *testing.T) {
	snap := accountSnapshot{
		cooldowns: map[int64][]pool.CooldownInfo{4: {{Model: "m"}}, 5: {{Model: "m"}}},
		paused:    map[int64]time.Time{3: time.Now().Add(time.Minute)},
		warmup:    map[int64]pool.WarmupState{5: {Limit: 1}, 6: {Limit: 1}},
	}
	acct := func(id int64, mut func(*store.Account)) *store.Account {
		a := &store.Account{ID: id, Status: store.StatusEnabled, ProxyID: 1}
		if mut != nil {
			mut(a)
		}
		return a
	}
	for _, c := range []struct {
		a            *store.Account
		requireProxy bool
		class        accountClass
		state        string
	}{
		{acct(1, func(a *store.Account) { a.Status = store.StatusDisabled }), false, classDisabled, statePending},
		{acct(3, nil), false, classPaused, statePaused},
		{acct(7, func(a *store.Account) { a.ProxyDisabled = true }), false, classPaused, statePaused},
		{acct(8, func(a *store.Account) { a.ProxyID = 0 }), true, classPaused, statePaused},
		{acct(8, func(a *store.Account) { a.ProxyID = 0 }), false, classAvailable, stateOK},
		{acct(4, nil), false, classCooling, stateCooling},
		{acct(5, nil), false, classCooling, stateCooling}, // 冷却优先于预热
		{acct(6, nil), false, classWarming, stateOK},
		{acct(9, nil), false, classAvailable, stateOK},
	} {
		got := classifyAccount(c.a, snap, c.requireProxy)
		if got != c.class || got.state() != c.state {
			t.Errorf("account %d (requireProxy %v): class %d state %s, want %d %s", c.a.ID, c.requireProxy, got, got.state(), c.class, c.state)
		}
	}
}
