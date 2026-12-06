package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/notify"
)

func qa(id int64, used, limit float64) quotaAccount {
	return quotaAccount{ID: id, Label: fmt.Sprintf("#%d", id), Credits: kiro.Credits{Used: used, Limit: limit}}
}

func titlesOf(msgs []notify.Message) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.Title)
	}
	return out
}

// 每档只发一次；跳过几档时只发达到的最高一档；用量降下来（重置）后档位跟着降、能再次通知；
// 事件关着时不发也不改档位；不在号池里的账号的档位删掉。
func TestPlanQuotaAlerts(t *testing.T) {
	levels := []int{80, 95, 100}

	msgs, st := planQuotaAlerts(levels, []quotaAccount{qa(1, 50, 100), qa(2, 85, 100)}, quotaAlertState{}, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完"}) {
		t.Fatalf("first: %v", got)
	}
	if st.Accounts[2] != 80 || st.Accounts[1] != 0 || st.Pool != 0 {
		t.Fatalf("state: %+v", st)
	}

	// 同一档不再发；号池合计 (90+85)/200 = 87.5% 到了 80。
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90, 100), qa(2, 85, 100)}, st, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完", "号池额度快用完"}) {
		t.Fatalf("second: %v", got)
	}
	if st.Accounts[1] != 80 || st.Accounts[2] != 80 || st.Pool != 80 {
		t.Fatalf("state: %+v", st)
	}

	// 账号 2 从 80 直接用完：只发"已用完"一条（100 档）。
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90, 100), qa(2, 100, 100)}, st, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度已用完", "号池额度快用完"}) {
		t.Fatalf("jump: %v", got)
	}
	if st.Accounts[2] != 100 || st.Pool != 95 {
		t.Fatalf("state: %+v", st)
	}
	if v := msgs[1].Fields[2].Value; v != "2 个，已用完 1 个" {
		t.Fatalf("pool count: %q", v)
	}

	// 账号 2 重置后用量回落：档位清掉，不发；再用到 80 时重新通知。
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90, 100), qa(2, 5, 100)}, st, true, true)
	if len(msgs) != 0 || st.Accounts[2] != 0 || st.Pool != 0 {
		t.Fatalf("reset: %v %+v", titlesOf(msgs), st)
	}
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90, 100), qa(2, 81, 100)}, st, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完", "号池额度快用完"}) {
		t.Fatalf("again: %v", got)
	}

	// 事件关着：不发，档位也不动；账号 1 不在号池里了，档位删掉。
	msgs, next := planQuotaAlerts(levels, []quotaAccount{qa(2, 99, 100)}, st, false, false)
	if len(msgs) != 0 || next.Accounts[2] != 80 || next.Pool != st.Pool {
		t.Fatalf("off: %v %+v", titlesOf(msgs), next)
	}
	if _, ok := next.Accounts[1]; ok {
		t.Fatalf("account 1 not pruned: %+v", next)
	}
}

func TestCreditsUsedText(t *testing.T) {
	for _, c := range []struct {
		used, limit float64
		want        string
	}{
		{1820.5, 2000, "1,820.5 / 2,000 credit（91%）"},
		{949.996, 1000, "950 / 1,000 credit（94%）"},
		{12, 50, "12 / 50 credit（24%）"},
		{1234567.891, 2000000, "1,234,567.89 / 2,000,000 credit（61%）"},
	} {
		if got := creditsUsedText(c.used, c.limit); got != c.want {
			t.Errorf("%v/%v: %q, want %q", c.used, c.limit, got, c.want)
		}
	}
}

// 端到端：号池合计用到告警线发"号池额度快用完"（默认开），账号的默认关；打开账号告警后保存设置马上补发；
// 同一档不重复；状态落库。
func TestQuotaAlertNotify(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	id := importTestAccount(t, srv, "ksk_quota")
	ctx := context.Background()
	setUsage := func(used, limit float64) {
		t.Helper()
		raw := fmt.Sprintf(`{"subscriptionInfo":{"subscriptionTitle":"KIRO PRO"},"nextDateReset":%d,
			"usageBreakdownList":[{"resourceType":"CREDIT","currentUsageWithPrecision":%g,"usageLimitWithPrecision":%g}]}`,
			time.Now().Add(72*time.Hour).Unix(), used, limit)
		if err := st.SetAccountSubscription(ctx, id, raw); err != nil {
			t.Fatal(err)
		}
		svc.reloadAccounts(ctx)
	}

	setUsage(850, 1000)
	if titles := hook.waitTitles(t, 1); len(titles) != 1 || titles[0] != "号池额度快用完" {
		t.Fatalf("pool alert: %v", titles)
	}
	setUsage(860, 1000) // 同一档，不再发

	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"events":{"quota_account":true},"quota_levels":[80,90]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save notify: %d %s", resp.StatusCode, readBody(resp))
	}
	if titles := hook.waitTitles(t, 2); len(titles) != 2 || titles[1] != "账号额度快用完" {
		t.Fatalf("account alert after enabling: %v", titles)
	}
	setUsage(920, 1000) // 到 90 档：账号和号池各一条
	hook.waitTitles(t, 4)
	time.Sleep(100 * time.Millisecond)
	if titles := hook.titles(); len(titles) != 4 {
		t.Fatalf("90%% alerts: %v", titles)
	}
	state, err := svc.loadQuotaAlertState(ctx)
	if err != nil || state.Accounts[id] != 90 || state.Pool != 90 {
		t.Fatalf("saved state: %+v %v", state, err)
	}

	// 告警线不合法时拒绝保存。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"quota_levels":[90,80]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad levels: %d", resp.StatusCode)
	}
}
