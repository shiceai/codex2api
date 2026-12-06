package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// qa 是一个最紧的窗口用了 used（百分比）的账号。
func qa(id int64, used float64) quotaAccount {
	return quotaAccount{ID: id, Label: fmt.Sprintf("#%d", id), Used: used / 100, Window: "5 小时", Reset: time.Now().Add(time.Hour)}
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

	msgs, st := planQuotaAlerts(levels, []quotaAccount{qa(1, 50), qa(2, 85)}, quotaAlertState{}, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完"}) {
		t.Fatalf("first: %v", got)
	}
	if st.Accounts[2] != 80 || st.Accounts[1] != 0 || st.Pool != 0 {
		t.Fatalf("state: %+v", st)
	}

	// 同一档不再发；号池平均 (90+85)/2 = 87.5% 到了 80。
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90), qa(2, 85)}, st, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完", "号池额度快用完"}) {
		t.Fatalf("second: %v", got)
	}
	if st.Accounts[1] != 80 || st.Accounts[2] != 80 || st.Pool != 80 {
		t.Fatalf("state: %+v", st)
	}

	// 账号 2 从 80 直接用完：只发"已用完"一条（100 档）。
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90), qa(2, 100)}, st, true, true)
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
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90), qa(2, 5)}, st, true, true)
	if len(msgs) != 0 || st.Accounts[2] != 0 || st.Pool != 0 {
		t.Fatalf("reset: %v %+v", titlesOf(msgs), st)
	}
	msgs, st = planQuotaAlerts(levels, []quotaAccount{qa(1, 90), qa(2, 81)}, st, true, true)
	if got := titlesOf(msgs); !reflect.DeepEqual(got, []string{"账号额度快用完", "号池额度快用完"}) {
		t.Fatalf("again: %v", got)
	}

	// 事件关着：不发，档位也不动；账号 1 不在号池里了，档位删掉。
	msgs, next := planQuotaAlerts(levels, []quotaAccount{qa(2, 99)}, st, false, false)
	if len(msgs) != 0 || next.Accounts[2] != 80 || next.Pool != st.Pool {
		t.Fatalf("off: %v %+v", titlesOf(msgs), next)
	}
	if _, ok := next.Accounts[1]; ok {
		t.Fatalf("account 1 not pruned: %+v", next)
	}
}

// 已用比例写成百分比，向下取整。
func TestUsedText(t *testing.T) {
	for used, want := range map[float64]string{0.91: "91%", 0.9499: "94%", 0.29: "29%", 1: "100%", 0: "0%"} {
		if got := usedText(used); got != want {
			t.Errorf("%v: %q, want %q", used, got, want)
		}
	}
}

// 告警按账号最紧的窗口（剩余最少的）算。
func TestTightestWindow(t *testing.T) {
	w, ok := tightestWindow([]upstream.QuotaWindow{{Name: "5 小时", Remaining: 0.6}, {Name: "每周", Remaining: 0.2}, {Name: "大模型", Remaining: 0.4}})
	if !ok || w.Name != "每周" {
		t.Fatalf("tightest: %+v %v", w, ok)
	}
	if _, ok := tightestWindow(nil); ok {
		t.Fatal("no windows")
	}
}

// 端到端：号池平均用到告警线发"号池额度快用完"（默认开），账号的默认关；打开账号告警后保存设置马上补发；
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
	id := importTestAccount(t, srv, "tok_quota")
	ctx := context.Background()
	setUsage := func(used float64) {
		t.Helper()
		windows := []upstream.QuotaWindow{{Name: "每周", Remaining: 1 - used/100, Reset: time.Now().Add(72 * time.Hour)}}
		if err := st.UpdateAccountSnapshot(ctx, id, store.AccountSnapshot{QuotaJSON: upstream.MarshalQuota(windows)}, false); err != nil {
			t.Fatal(err)
		}
		svc.reloadAccounts(ctx)
	}

	setUsage(85)
	if titles := hook.waitTitles(t, 1); len(titles) != 1 || titles[0] != "号池额度快用完" {
		t.Fatalf("pool alert: %v", titles)
	}
	setUsage(86) // 同一档，不再发

	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"events":{"quota_account":true},"quota_levels":[80,90]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save notify: %d %s", resp.StatusCode, readBody(resp))
	}
	if titles := hook.waitTitles(t, 2); len(titles) != 2 || titles[1] != "账号额度快用完" {
		t.Fatalf("account alert after enabling: %v", titles)
	}
	setUsage(92) // 到 90 档：账号和号池各一条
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
