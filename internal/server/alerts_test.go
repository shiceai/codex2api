package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// 告警从触发到通知：上游说 Key 无效时停用账号、通知"API Key 已失效"（邮箱打码）；号池里只有这一个号时，同一个请求
// 接着就没号可用，再通知"没有可用账号"，写明请求的模型、恢复时间不确定。两条通知到达的顺序不固定。
func TestAccountAlerts(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	id := importTestAccount(t, srv, "ksk_alert")
	auth := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"k"}`)}

	up.Script("ksk_alert", mockupstream.InvalidKey)
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("hi")); resp.StatusCode == http.StatusOK {
		t.Fatal("Key 无效时请求应失败")
	}
	titles := hook.waitTitles(t, 2)
	if len(titles) != 2 || !contains(titles, "账号的 API Key 已失效") || !contains(titles, "没有可用账号") {
		t.Fatalf("应收到 Key 失效和没号可用两条通知：%v", titles)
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
		if title == "没有可用账号" && (!strings.Contains(body, "claude-sonnet-4.5") || !strings.Contains(body, "不确定")) {
			t.Fatalf("没号通知应写明模型和恢复时间不确定：%s", body)
		}
	}
	// 之后的请求仍没号，同一个模型的没号通知限频，不再重复。
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messagesBody("hi")); resp.StatusCode == http.StatusOK {
		t.Fatal("没号时请求应失败")
	}
	if titles := hook.waitTitles(t, 3); len(titles) != 2 {
		t.Fatalf("没号通知应限频：%v", titles)
	}
}

// 后台测试发现原来正常的代理坏了：通知"代理测试失败"（这个事件默认关，要先打开）；手动测试和一直就坏的代理不通知。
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
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/notify", nil, `{"events":{"proxy_failed":true}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("打开代理测试失败的通知：%d %s", resp.StatusCode, readBody(resp))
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
