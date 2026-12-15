package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 提前天数以内、还没到期的通知一次；通知过的同一个到期时间不再发；续费后（到期时间变了）状态换掉，到时再通知；
// 已过期、还早的不发；不在列表里的账号的状态不留。
func TestPlanExpiringAlerts(t *testing.T) {
	now := time.Now()
	pa := func(id int64, in time.Duration) planAccount {
		return planAccount{ID: id, Label: fmt.Sprintf("#%d", id), Plan: "Plus", Expires: now.Add(in).Truncate(time.Millisecond)}
	}
	soon, later, past := pa(1, 2*24*time.Hour), pa(2, 5*24*time.Hour), pa(3, -time.Hour)
	msgs, next := planExpiringAlerts(3, []planAccount{soon, later, past}, map[int64]int64{9: 1}, now)
	if len(msgs) != 1 || msgs[0].Title != "账号订阅快到期" || msgs[0].Event != "plan_expiring" {
		t.Fatalf("first check: %v", titlesOf(msgs))
	}
	if want := map[int64]int64{1: soon.Expires.UnixMilli()}; !reflect.DeepEqual(next, want) {
		t.Fatalf("state: %v", next)
	}
	if left := fmt.Sprint(msgs[0].Fields); !strings.Contains(left, "1 天") {
		t.Fatalf("days left: %s", left)
	}

	// 同一个到期时间不重复。
	msgs, next2 := planExpiringAlerts(3, []planAccount{soon, later}, next, now)
	if len(msgs) != 0 || !reflect.DeepEqual(next2, next) {
		t.Fatalf("repeat: %v %v", titlesOf(msgs), next2)
	}

	// 续费：到期时间推后一个月，状态清掉；临近新的到期时间再通知。
	renewed := pa(1, 32*24*time.Hour)
	if msgs, next = planExpiringAlerts(3, []planAccount{renewed}, next, now); len(msgs) != 0 || len(next) != 0 {
		t.Fatalf("renewed: %v %v", titlesOf(msgs), next)
	}
	if msgs, _ = planExpiringAlerts(3, []planAccount{renewed}, next, renewed.Expires.Add(-12*time.Hour)); len(msgs) != 1 {
		t.Fatalf("renewed expiring: %v", titlesOf(msgs))
	}
	if got := daysLeftText(12 * time.Hour); got != "不到 1 天" {
		t.Fatalf("daysLeftText: %q", got)
	}
}

// 端到端：账号的订阅快到期时通知一次（默认开），刷新后不重复、状态落库；套餐降成 Free 时通知"订阅已过期"。
func TestPlanAlertNotify(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	expires := time.Now().Add(36 * time.Hour).Truncate(time.Millisecond)
	up.SetPlan("tok_plan", mockupstream.Plan{Name: "Mock Plus", Tier: mockupstream.PlanPro, Expires: expires})
	id := importTestAccount(t, srv, "tok_plan")
	if titles := hook.waitTitles(t, 1); len(titles) != 1 || titles[0] != "账号订阅快到期" {
		t.Fatalf("expiring alert: %v", titles)
	}
	ctx := context.Background()
	svc.reloadAccounts(ctx)
	state, err := svc.loadPlanAlertState(ctx)
	if err != nil || state[id] != expires.UnixMilli() {
		t.Fatalf("saved state: %v %v", state, err)
	}

	up.SetPlan("tok_plan", mockupstream.Plan{Name: "Mock Free", Tier: upstream.TierFree})
	if resp := doReq(t, srv, http.MethodPost, fmt.Sprintf("/api/admin/accounts/%d/sync", id), nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("sync: %d %s", resp.StatusCode, readBody(resp))
	}
	hook.waitTitles(t, 2)
	time.Sleep(100 * time.Millisecond)
	if titles := hook.titles(); len(titles) != 2 || titles[1] != "账号订阅已过期" {
		t.Fatalf("expired alert: %v", titles)
	}
	if body := fmt.Sprint(hook.bodies[1]); !strings.Contains(body, "Mock Plus") || !strings.Contains(body, "到期时间") {
		t.Fatalf("expired body: %s", body)
	}

	// 提前天数不合法时拒绝保存。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"plan_expiring_days":0}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad days: %d", resp.StatusCode)
	}
}
