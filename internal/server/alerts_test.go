package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 告警从触发到通知：上游说凭据无效时停用账号、通知"凭据已失效"（邮箱打码）；号池里只有这一个号时，同一个请求
// 接着就没号可用，再通知"没有可用账号"，写明请求的模型、恢复时间不确定。两条通知到达的顺序不固定。
func TestAccountAlerts(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	id := importTestAccount(t, srv, "tok_alert")
	auth := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"k"}`)}

	up.Script("tok_alert", mockupstream.InvalidToken)
	if resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi")); resp.StatusCode == http.StatusOK {
		t.Fatal("凭据无效时请求应失败")
	}
	titles := hook.waitTitles(t, 2)
	if len(titles) != 2 || !contains(titles, "账号的凭据已失效") || !contains(titles, "没有可用账号") {
		t.Fatalf("应收到凭据失效和没号可用两条通知：%v", titles)
	}
	a, err := st.GetAccount(context.Background(), svc.enc, id)
	if err != nil || a.Status != store.StatusDisabled {
		t.Fatalf("账号应被停用：%+v %v", a, err)
	}
	for i, title := range titles {
		body := fmt.Sprint(hook.bodies[i])
		if a.Email != "" && strings.Contains(body, a.Email) {
			t.Fatalf("通知里邮箱应打码：%s", body)
		}
		if title == "没有可用账号" && (!strings.Contains(body, "mock-standard") || !strings.Contains(body, "不确定")) {
			t.Fatalf("没号通知应写明模型和恢复时间不确定：%s", body)
		}
	}
	// 之后的请求仍没号，同一个模型的没号通知限频，不再重复。
	if resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi")); resp.StatusCode == http.StatusOK {
		t.Fatal("没号时请求应失败")
	}
	if titles := hook.waitTitles(t, 3); len(titles) != 2 {
		t.Fatalf("没号通知应限频：%v", titles)
	}
}

// 后台测试发现原来正常的代理坏了：通知"代理测试失败"；手动测试和一直就坏的代理不通知。
func TestProxyFailedAlert(t *testing.T) {
	testEndpoints(t, http.StatusOK)
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	ctx := context.Background()
	fwd, _ := testForwardProxy(t)
	p := &store.Proxy{Name: "fwd", URL: fwd.URL}
	if err := st.CreateProxy(ctx, svc.enc, p); err != nil {
		t.Fatal(err)
	}
	check := func(background bool) {
		t.Helper()
		proxies, err := st.ListProxies(ctx, svc.enc)
		if err != nil {
			t.Fatal(err)
		}
		svc.checkProxies(ctx, proxies, background)
	}
	check(true) // 第一次测试通过
	fwd.Close()
	check(false) // 手动测试失败：管理端当场看得到，不通知
	check(true)  // 上次已经失败：不重复通知
	if titles := hook.waitTitles(t, 1); len(titles) != 0 {
		t.Fatalf("手动测试、一直就坏的代理不应通知：%v", titles)
	}

	fwd2, _ := testForwardProxy(t)
	p2 := &store.Proxy{Name: "fwd2", URL: fwd2.URL}
	if err := st.CreateProxy(ctx, svc.enc, p2); err != nil {
		t.Fatal(err)
	}
	check(true)
	fwd2.Close()
	check(true)
	titles := hook.waitTitles(t, 1)
	if len(titles) != 1 || titles[0] != "代理测试失败" || !strings.Contains(fmt.Sprint(hook.bodies[0]), "fwd2") {
		t.Fatalf("原来正常的代理坏了应通知：%v %v", titles, hook.bodies)
	}
}

// 请求连不上代理：马上测试这个代理，记下没通过并通知，接连失败的请求不重复测；之后后台每次扫描都重测没通过的，直到恢复。
// 停用的代理不测。
func TestProxyRetestedOnRequestFailure(t *testing.T) {
	testEndpoints(t, http.StatusOK)
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	// 号池只有这一个号，代理坏了会接着没号可用：关掉那条通知，只看代理的。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"events":{"no_account":false}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("修改通知设置失败：%d", resp.StatusCode)
	}
	id := importTestAccount(t, srv, "tok_proxy")
	auth := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"k"}`)}

	ctx := context.Background()
	var used atomic.Int64
	fwd := httptest.NewServer(forwardHandler(&used))
	addr := fwd.Listener.Addr().String()
	p := &store.Proxy{Name: "fwd", URL: fwd.URL}
	if err := st.CreateProxy(ctx, svc.enc, p); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAccountsProxy(ctx, map[int64]int64{id: p.ID}); err != nil {
		t.Fatal(err)
	}
	svc.reloadAccounts(ctx)
	check := func() *store.Proxy {
		t.Helper()
		got, err := st.GetProxy(ctx, svc.enc, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	svc.recheckStaleProxies() // 没测过的：后台测一次
	if got := check(); got.CheckedAt == 0 || got.CheckError != "" {
		t.Fatalf("代理应测试通过：%+v", got)
	}

	fwd.Close()
	if resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi")); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("连不上代理时应返回 503：%d", resp.StatusCode)
	}
	titles := hook.waitTitles(t, 1)
	if len(titles) != 1 || titles[0] != "代理测试失败" || !strings.Contains(fmt.Sprint(hook.bodies[0]), "fwd") {
		t.Fatalf("应马上测试并通知：%v", titles)
	}
	failed := check()
	for deadline := time.Now().Add(5 * time.Second); failed.CheckError == "" && time.Now().Before(deadline); failed = check() {
		time.Sleep(20 * time.Millisecond) // 先通知、再记结果
	}
	if failed.CheckError == "" {
		t.Fatal("应记下代理没通过")
	}
	forget := func() {
		svc.retests.mu.Lock()
		defer svc.retests.mu.Unlock()
		clear(svc.retests.at)
	}
	forget()
	svc.retestProxy(p.ID)
	if got := check(); got.CheckedAt != failed.CheckedAt {
		t.Fatal("已经知道没通过的留给后台重测，不应马上再测")
	}

	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	back := httptest.NewUnstartedServer(forwardHandler(&used))
	back.Listener.Close()
	back.Listener = l
	back.Start()
	defer back.Close()
	svc.recheckStaleProxies()
	recovered := check()
	if recovered.CheckError != "" {
		t.Fatalf("没通过的代理应重测到恢复：%s", recovered.CheckError)
	}
	n := used.Load()
	svc.recheckStaleProxies()
	if used.Load() != n {
		t.Fatal("恢复后不应每次扫描都测")
	}
	svc.retestProxy(p.ID)
	if used.Load() != n {
		t.Fatal("间隔内不应重复测")
	}
	forget()
	svc.retestProxy(p.ID)
	if used.Load() == n {
		t.Fatal("过了间隔，请求连不上时应再测")
	}
	n = used.Load()
	if _, err := st.SetProxiesStatus(ctx, []int64{p.ID}, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	forget()
	svc.retestProxy(p.ID)
	if used.Load() != n {
		t.Fatal("停用的代理不应测")
	}
}

// 令牌提前续期失败的通知：refresh token 作废的提示在到期前处理；连不上的说明会自动重试，不带错误原文（里面可能有代理地址）。
func TestTokenRenewFailedAlert(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	id := importTestAccount(t, srv, "tok_renew")
	until := time.Now().Add(20 * time.Hour)
	refused := upstream.NewFailure(http.StatusUnauthorized, upstream.KindUnauthorized, "refresh token 已作废，要重新登录", nil)
	for _, c := range []struct {
		err       error
		want, not string
	}{
		{&refused, "请在到期前", "重试"},
		{errors.New("socks connect 10.1.2.3:1080: refused"), "每小时自动重试", "10.1.2.3"},
	} {
		m, ok := svc.relayEventMessage(t.Context(), relay.Event{Type: relay.EventTokenRenewFailed, AccountID: id, Until: until, Err: c.err})
		text := fmt.Sprint(m.Fields)
		if !ok || m.Event != notify.EventTokenInvalid || m.Title != "账号令牌续期失败" || !strings.Contains(text, c.want) || strings.Contains(text, c.not) {
			t.Fatalf("通知不对：%+v", m)
		}
	}
}
