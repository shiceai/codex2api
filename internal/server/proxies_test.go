package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/store"
)

// testForwardProxy 是测试用的 HTTP 正向代理：转发明文 HTTP 请求（mock 上游是 http）并计数。
func testForwardProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(forwardHandler(&n))
	t.Cleanup(srv.Close)
	return srv, &n
}

// forwardHandler 是正向代理的处理函数，每个请求给 n 加一。
func forwardHandler(n *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

type testProxyView struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Host          string `json:"host"`
	Username      string `json:"username"`
	EgressIP      string `json:"egress_ip"`
	EgressCountry string `json:"egress_country"`
	CheckError    string `json:"check_error"`
	Accounts      []struct {
		ID int64 `json:"id"`
	} `json:"accounts"`
}

func listProxies(t *testing.T, srv *httptest.Server) ([]testProxyView, string) {
	t.Helper()
	resp := doReq(t, srv, http.MethodGet, "/api/admin/proxies", nil, "")
	raw := readBody(resp)
	var out struct {
		Proxies []testProxyView `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("proxies: %v %s", err, raw)
	}
	return out.Proxies, raw
}

// 添加代理：完整地址和 host:port:user:pass 都行，重复的跳过，格式不对的报错；接口不返回密码。
func TestAddProxies(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	body, _ := json.Marshal(map[string]string{"scheme": "socks5", "text": "http://u1:secret1@10.0.0.1:8080\n10.0.0.2:1080:u2:secret2\nsocks5h://u3:secret3@10.0.0.3:1080\n\nbad line\nhttp://u1:secret1@10.0.0.1:8080\n"})
	resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body))
	var res struct {
		Results []proxyAddResult `json:"results"`
	}
	decode(t, resp, &res)
	statuses := []string{}
	for _, r := range res.Results {
		statuses = append(statuses, r.Status)
		if strings.Contains(r.Line, "secret") {
			t.Fatalf("password echoed: %q", r.Line)
		}
	}
	if strings.Join(statuses, ",") != "added,added,added,invalid,duplicate" {
		t.Fatalf("statuses: %v", statuses)
	}
	list, raw := listProxies(t, srv)
	if len(list) != 3 || list[1].Host != "10.0.0.2:1080" || list[1].Username != "u2" ||
		!strings.Contains(raw, `"scheme":"socks5h"`) || strings.Contains(raw, "secret") {
		t.Fatalf("list: %s", raw)
	}
	id := strconv.FormatInt(list[0].ID, 10)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, `{"name":"东京 1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %s", resp.StatusCode, readBody(resp))
	}
	// 名称长度按字数算：64 个汉字能存，65 个不行。
	long := strings.Repeat("东", proxyNameMax)
	for name, code := range map[string]int{long: http.StatusOK, long + "京": http.StatusBadRequest} {
		b, _ := json.Marshal(map[string]string{"name": name})
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, string(b)); resp.StatusCode != code {
			t.Fatalf("rename %d chars: %d %s", len([]rune(name)), resp.StatusCode, readBody(resp))
		}
	}
	if resp := doReq(t, srv, http.MethodDelete, "/api/admin/proxies/"+id, nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
}

// 代理的时区：手动指定的要是 IANA 时区名（Local 不收），空串改回跟随出口，不给 timezone 时不动；
// 改了之后绑定它的账号的快照跟着更新（请求按它改写时区）。
func TestProxyTimezoneAPI(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, `{"text":"10.0.0.1:8080"}`))
	list, _ := listProxies(t, srv)
	id := strconv.FormatInt(list[0].ID, 10)
	acc := &store.Account{Identity: "u1", Credential: "tok"}
	if err := svc.store.CreateAccount(context.Background(), svc.enc, acc); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.SetAccountsProxy(context.Background(), map[int64]int64{acc.ID: list[0].ID}); err != nil {
		t.Fatal(err)
	}
	svc.reloadAccounts(context.Background())
	zoneOf := func() (string, string) {
		_, raw := listProxies(t, srv)
		var out struct {
			Proxies []struct {
				Timezone string `json:"timezone"`
			} `json:"proxies"`
		}
		_ = json.Unmarshal([]byte(raw), &out)
		for _, a := range svc.relay.Accounts() {
			if a.ID == acc.ID {
				return out.Proxies[0].Timezone, a.ProxyTimezone
			}
		}
		return out.Proxies[0].Timezone, "（不在号池）"
	}
	for body, code := range map[string]int{
		`{"timezone":"Local"}`:     http.StatusBadRequest,
		`{"timezone":"Mars/Base"}`: http.StatusBadRequest,
	} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, body); resp.StatusCode != code {
			t.Fatalf("%s: %d %s", body, resp.StatusCode, readBody(resp))
		}
	}
	readBody(doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, `{"timezone":" America/New_York "}`))
	if v, a := zoneOf(); v != "America/New_York" || a != "America/New_York" {
		t.Fatalf("手动指定：接口 %q 账号 %q", v, a)
	}
	readBody(doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, `{"name":"东京"}`))
	if v, _ := zoneOf(); v != "America/New_York" {
		t.Fatalf("不给 timezone 时应不动：%q", v)
	}
	readBody(doReq(t, srv, http.MethodPut, "/api/admin/proxies/"+id, nil, `{"timezone":""}`))
	if v, a := zoneOf(); v != "" || a != "" {
		t.Fatalf("改回跟随出口：接口 %q 账号 %q", v, a)
	}
}

// 批量重命名：名称去掉首尾空格后写入；空名、超长（按字数算）、有代理不存在时整批不改。
func TestRenameProxies(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	body, _ := json.Marshal(map[string]string{"text": "10.0.0.1:8080\n10.0.0.2:8080\n10.0.0.3:8080"})
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body)))
	list, _ := listProxies(t, srv)
	if len(list) != 3 {
		t.Fatalf("proxies: %d", len(list))
	}
	items := func(names ...string) string {
		var out []map[string]any
		for i, n := range names {
			out = append(out, map[string]any{"id": list[i].ID, "name": n})
		}
		b, _ := json.Marshal(map[string]any{"items": out})
		return string(b)
	}
	names := func() string {
		cur, _ := listProxies(t, srv)
		var out []string
		for _, p := range cur {
			out = append(out, p.Name)
		}
		return strings.Join(out, ",")
	}

	resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/rename", nil, items(" 美国-01 ", "美国-02"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %s", resp.StatusCode, readBody(resp))
	}
	if got := names(); got != "美国-01,美国-02,10.0.0.3:8080" {
		t.Fatalf("names: %s", got)
	}

	long := strings.Repeat("代", proxyNameMax)
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/rename", nil, items(long, long, long)); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d 个汉字应能保存: %d %s", proxyNameMax, resp.StatusCode, readBody(resp))
	}
	for _, c := range []struct {
		name string
		body string
		code int
	}{
		{"空名", items("A", " "), http.StatusBadRequest},
		{"超长", items("A", long+"x"), http.StatusBadRequest},
		{"没有条目", `{"items":[]}`, http.StatusBadRequest},
		{"代理不存在", `{"items":[{"id":` + strconv.FormatInt(list[0].ID, 10) + `,"name":"A"},{"id":99999,"name":"B"}]}`, http.StatusNotFound},
	} {
		if resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/rename", nil, c.body); resp.StatusCode != c.code {
			t.Fatalf("%s: %d %s", c.name, resp.StatusCode, readBody(resp))
		}
	}
	if got := names(); got != strings.Join([]string{long, long, long}, ",") {
		t.Fatalf("失败的请求不应改名: %s", got)
	}
}

// 添加账号时自动分配代理：查额度、取模型目录、生成请求都经代理；代理还绑着账号时不能删；
// 没有空闲代理时自动分配报错；改成直连后不再经代理。
func TestAccountProxyBinding(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	proxy, through := testForwardProxy(t)
	body, _ := json.Marshal(map[string]string{"text": proxy.URL})
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body)))
	list, _ := listProxies(t, srv)
	proxyID := strconv.FormatInt(list[0].ID, 10)

	imported := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1","proxy":{"mode":"auto"}}`)
	a, err := st.GetAccount(context.Background(), svc.enc, imported.Account.ID)
	if err != nil || a.ProxyID != list[0].ID {
		t.Fatalf("account proxy: %v %+v", err, a)
	}
	afterImport := through.Load()
	if afterImport < 2 { // 额度、模型目录
		t.Fatalf("import requests via proxy: %d", afterImport)
	}

	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"k"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)
	generate := func() int {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses",
			map[string]string{"x-api-key": key.Secret}, responsesBody("hi"))
		readBody(resp)
		return resp.StatusCode
	}
	if code := generate(); code != http.StatusOK || through.Load() <= afterImport {
		t.Fatalf("generate via proxy: %d (proxy %d -> %d)", code, afterImport, through.Load())
	}

	if resp := doReq(t, srv, http.MethodDelete, "/api/admin/proxies/"+proxyID, nil, ""); resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete bound proxy: %d", resp.StatusCode)
	}
	// 唯一空闲的代理最近检测失败：自动分配不用它。
	bad := &store.Proxy{Name: "bad", URL: "http://127.0.0.1:1"}
	if err := st.CreateProxy(context.Background(), svc.enc, bad); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProxyCheck(context.Background(), bad.ID, store.ProxyCheck{Error: "连不上代理"}); err != nil {
		t.Fatal(err)
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"credential":"rt-2","proxy":{"mode":"auto"}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("auto without free proxy: %d %s", resp.StatusCode, readBody(resp))
	}

	ids := `{"ids":[` + strconv.FormatInt(a.ID, 10) + `],"mode":"none"}`
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/assign-proxy", nil, ids); resp.StatusCode != http.StatusOK {
		t.Fatalf("assign none: %d %s", resp.StatusCode, readBody(resp))
	}
	before := through.Load()
	if code := generate(); code != http.StatusOK || through.Load() != before {
		t.Fatalf("direct after unbind: %d proxy %d -> %d", code, before, through.Load())
	}

	// 只用绑定了代理的账号：唯一的账号没绑代理，请求没有账号可用。
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""); resp.StatusCode == http.StatusOK {
		var sched struct {
			Settings map[string]any `json:"settings"`
		}
		decode(t, resp, &sched)
		sched.Settings["require_proxy"] = true
		b, _ := json.Marshal(sched.Settings)
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, string(b)); resp.StatusCode != http.StatusOK {
			t.Fatalf("require proxy: %d %s", resp.StatusCode, readBody(resp))
		}
	}
	if code := generate(); code == http.StatusOK {
		t.Fatal("unbound account should not be used when proxy is required")
	}
}

// 代理连不上：同一账号再试一次仍失败后暂停调度，回 503、不回落直连，尝试记录为代理故障。
func TestProxyDownPausesAccount(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	id := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1"}`).Account.ID

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close()
	p := &store.Proxy{Name: "dead", URL: dead}
	if err := st.CreateProxy(ctx, svc.enc, p); err != nil {
		t.Fatal(err)
	}
	body := `{"proxy_id":` + strconv.FormatInt(p.ID, 10) + `}`
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/proxy", nil, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("bind: %d %s", resp.StatusCode, readBody(resp))
	}

	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"k"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)
	resp = doReq(t, srv, http.MethodPost, "/v1/responses",
		map[string]string{"x-api-key": key.Secret}, responsesBody("hi"))
	readBody(resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("request through dead proxy: %d, want 503", resp.StatusCode)
	}
	logs := waitUsage(t, st, 1)
	var d store.UsageDetail
	_ = json.Unmarshal(logs[0].Detail, &d)
	if len(d.Attempts) != 2 || d.Attempts[0].Result != "proxy" || d.Attempts[1].Result != "proxy" || d.Error == nil || d.Error.Kind != "proxy" {
		t.Fatalf("usage detail: %+v", d)
	}
	if paused := svc.relay.Paused(); paused[id].IsZero() {
		t.Fatal("account not paused after proxy failure")
	}
}

// testEndpoints 把取出口的两个地址换成本地服务：ipinfo（geoStatus 不是 200 时失败）、Cloudflare trace；返回本地的
// 探测地址（代替适配给的 upstream.Pinger 地址）。
func testEndpoints(t *testing.T, geoStatus int) string {
	t.Helper()
	geo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if geoStatus != http.StatusOK {
			w.WriteHeader(geoStatus)
			return
		}
		_, _ = w.Write([]byte(`{"ip":"203.0.113.9","city":"Tokyo","region":"Tokyo","country":"JP","org":"AS64500 Example","timezone":"Asia/Tokyo"}`))
	}))
	trace := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fl=1\nip=203.0.113.10\nloc=US\n"))
	}))
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(func() { geo.Close(); trace.Close(); ping.Close() })
	oldGeo, oldTrace := egressGeoURL, egressTraceURL
	egressGeoURL, egressTraceURL = geo.URL, trace.URL
	t.Cleanup(func() { egressGeoURL, egressTraceURL = oldGeo, oldTrace })
	return ping.URL
}

type testCheckView struct {
	EgressIP      string `json:"egress_ip"`
	EgressCountry string `json:"egress_country"`
	EgressCity    string `json:"egress_city"`
	EgressOrg     string `json:"egress_org"`
	EgressZone    string `json:"egress_timezone"`
	ConnectMs     int64  `json:"connect_ms"`
	LatencyMs     int64  `json:"latency_ms"`
	CheckError    string `json:"check_error"`
}

func checkOneProxy(t *testing.T, geoStatus int, withPing bool) (testCheckView, int64) {
	t.Helper()
	ping := testEndpoints(t, geoStatus)
	svc, _ := newTestService(t)
	if withPing {
		svc.pingURL = ping
	}
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	proxy, through := testForwardProxy(t)
	body, _ := json.Marshal(map[string]string{"text": proxy.URL})
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body)))
	resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/check", nil, `{"ids":[]}`)
	var out struct {
		Proxies []testCheckView `json:"proxies"`
	}
	decode(t, resp, &out)
	if len(out.Proxies) != 1 {
		t.Fatalf("proxies: %+v", out.Proxies)
	}
	return out.Proxies[0], through.Load()
}

// 测试代理：经代理取 ipinfo 的出口信息，再测到代理和到上游的延迟（经代理请求两次适配给的探测地址）；
// 适配没给探测地址时只测出口。
func TestTestProxy(t *testing.T) {
	v, through := checkOneProxy(t, http.StatusOK, true)
	if v.EgressIP != "203.0.113.9" || v.EgressCountry != "JP" || v.EgressCity != "Tokyo" || v.EgressOrg != "AS64500 Example" || v.EgressZone != "Asia/Tokyo" ||
		v.ConnectMs <= 0 || v.LatencyMs <= 0 || v.CheckError != "" || through != 3 {
		t.Fatalf("test: %+v via %d", v, through)
	}
	v, through = checkOneProxy(t, http.StatusOK, false)
	if v.EgressIP != "203.0.113.9" || v.ConnectMs != 0 || v.LatencyMs != 0 || v.CheckError != "" || through != 1 {
		t.Fatalf("without ping: %+v via %d", v, through)
	}
}

// ipinfo 取不到时退回 Cloudflare trace，只有 IP 和国家。
func TestTestProxyFallsBackToTrace(t *testing.T) {
	v, _ := checkOneProxy(t, http.StatusTooManyRequests, true)
	if v.EgressIP != "203.0.113.10" || v.EgressCountry != "US" || v.EgressCity != "" || v.EgressZone != "" || v.ConnectMs <= 0 || v.LatencyMs <= 0 || v.CheckError != "" {
		t.Fatalf("fallback: %+v", v)
	}
}

// 测延迟：第二次请求复用第一次的连接（代理只收到一条新连接），所以到上游不含建连；
// 代理连得上、经代理请求失败时，到代理的耗时仍然记下。
func TestLatency(t *testing.T) {
	ping := testEndpoints(t, http.StatusOK)
	var requests, conns atomic.Int64
	proxy := httptest.NewUnstartedServer(forwardHandler(&requests))
	proxy.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	proxy.Start()
	t.Cleanup(proxy.Close)

	connect, rtt, err := latency(context.Background(), &outbound.Traffic{}, proxy.URL, ping)
	if err != nil || connect <= 0 || rtt <= 0 || requests.Load() != 2 || conns.Load() != 1 {
		t.Fatalf("latency: connect=%d rtt=%d err=%v requests=%d conns=%d", connect, rtt, err, requests.Load(), conns.Load())
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + l.Addr().String()
	l.Close()
	connect, rtt, err = latency(context.Background(), &outbound.Traffic{}, proxy.URL, down)
	if err == nil || connect <= 0 || rtt != 0 {
		t.Fatalf("upstream down: connect=%d rtt=%d err=%v", connect, rtt, err)
	}
}

// 停用代理：自动分配不用它，不能绑到它上面，绑定它的账号暂停调度（不改成直连）；启用后恢复。
func TestDisableProxy(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	proxy, through := testForwardProxy(t)
	body, _ := json.Marshal(map[string]string{"text": proxy.URL})
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body)))
	list, _ := listProxies(t, srv)
	ids := `{"ids":[` + strconv.FormatInt(list[0].ID, 10) + `]}`
	id := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1","proxy":{"mode":"auto"}}`).Account.ID

	if resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/disable", nil, ids); resp.StatusCode != http.StatusOK {
		t.Fatalf("disable: %d %s", resp.StatusCode, readBody(resp))
	}
	a, err := st.GetAccount(context.Background(), svc.enc, id)
	if err != nil || !a.ProxyDisabled {
		t.Fatalf("account proxy disabled: %v %+v", err, a)
	}
	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"k"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)
	generate := func() int {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses",
			map[string]string{"x-api-key": key.Secret}, responsesBody("hi"))
		readBody(resp)
		return resp.StatusCode
	}
	before := through.Load()
	if code := generate(); code == http.StatusOK || through.Load() != before {
		t.Fatalf("account with disabled proxy used: %d (proxy %d -> %d)", code, before, through.Load())
	}
	bind := `{"ids":[` + strconv.FormatInt(id, 10) + `],"mode":"proxy","proxy_id":` + strconv.FormatInt(list[0].ID, 10) + `}`
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/assign-proxy", nil, bind); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bind to disabled proxy: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/proxies/enable", nil, ids); resp.StatusCode != http.StatusOK {
		t.Fatalf("enable: %d", resp.StatusCode)
	}
	if code := generate(); code != http.StatusOK || through.Load() == before {
		t.Fatalf("after enable: %d", code)
	}
}

// 不带协议的几种常见写法都能认出来，协议按选的来。
func TestNormalizeProxy(t *testing.T) {
	cases := []struct{ in, scheme, want string }{
		{"socks5h://u:p@1.2.3.4:1080", "http", "socks5h://u:p@1.2.3.4:1080"},
		{"user:pass@1.2.3.4:8080", "socks5h", "socks5h://user:pass@1.2.3.4:8080"},
		{"1.2.3.4:8080@user:pass", "http", "http://user:pass@1.2.3.4:8080"},
		{"1.2.3.4:8080:user:pass", "http", "http://user:pass@1.2.3.4:8080"},
		{"user:pass:proxy.example.com:1080", "socks5", "socks5://user:pass@proxy.example.com:1080"},
		{"1.2.3.4:8080", "https", "https://1.2.3.4:8080"},
		{"user@1.2.3.4:8080", "http", "http://user@1.2.3.4:8080"},
		{"user:p@ss@1.2.3.4:8080", "http", "http://user:p%40ss@1.2.3.4:8080"},
		{"u:p@[2001:db8::1]:1080", "socks5", "socks5://u:p@[2001:db8::1]:1080"},
	}
	for _, c := range cases {
		got, err := normalizeProxy(c.in, c.scheme)
		if err != nil || got != c.want {
			t.Errorf("normalizeProxy(%q, %q) = %q, %v; want %q", c.in, c.scheme, got, err, c.want)
		}
	}
	for _, bad := range []string{"1.2.3", "user:pass@host", "a:b:c", "1.2.3.4:99999", "user:pass:host:port"} {
		if got, err := normalizeProxy(bad, "http"); err == nil {
			t.Errorf("normalizeProxy(%q) = %q, want error", bad, got)
		}
	}
}

// 凭据里指定了代理（适配实现 upstream.ProxySpecifier）：按它绑定新账号，导入的请求就经它出网，代理列表里没有的
// 自动添加，同一地址只加一个；指定直连时不用管理端选的代理；指定的代理已停用或地址不对时不导入。
func TestImportSpecifiedProxy(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	proxy, through := testForwardProxy(t)
	importDoc := func(token, proxyField, choice string) *http.Response {
		doc := `{"token":"` + token + `"` + proxyField + `}`
		body, _ := json.Marshal(map[string]any{"credential": doc, "proxy": json.RawMessage(choice)})
		return doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, string(body))
	}
	bound := func(resp *http.Response) *store.Account {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("import: %d %s", resp.StatusCode, readBody(resp))
		}
		var out importResponse
		decode(t, resp, &out)
		a, err := st.GetAccount(ctx, svc.enc, out.Account.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	a := bound(importDoc("tok_p", `,"proxy":"`+proxy.URL+`"`, `{"mode":"none"}`))
	list, _ := st.ListProxies(ctx, svc.enc)
	if len(list) != 1 || list[0].URL != proxy.URL || a.ProxyID != list[0].ID || through.Load() < 2 {
		t.Fatalf("specified proxy: %+v account proxy %d via proxy %d", list, a.ProxyID, through.Load())
	}
	if b := bound(importDoc("tok_q", `,"proxy":"`+proxy.URL+`"`, `{"mode":"none"}`)); b.ProxyID != list[0].ID {
		t.Fatalf("same proxy should be reused: %d", b.ProxyID)
	}
	if list, _ = st.ListProxies(ctx, svc.enc); len(list) != 1 {
		t.Fatalf("proxy added twice: %d", len(list))
	}
	choice := `{"mode":"proxy","proxy_id":` + strconv.FormatInt(list[0].ID, 10) + `}`
	if d := bound(importDoc("tok_d", `,"proxy":""`, choice)); d.ProxyID != 0 {
		t.Fatalf("direct specified, got proxy %d", d.ProxyID)
	}
	if n := bound(importDoc("tok_n", "", choice)); n.ProxyID != list[0].ID {
		t.Fatalf("not specified should use the choice: %d", n.ProxyID)
	}

	if _, err := st.SetProxiesStatus(ctx, []int64{list[0].ID}, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if resp := importDoc("tok_e", `,"proxy":"`+proxy.URL+`"`, `{"mode":"none"}`); resp.StatusCode != http.StatusBadRequest || !strings.Contains(readBody(resp), "已停用") {
		t.Fatalf("disabled proxy: %d", resp.StatusCode)
	}
	if resp := importDoc("tok_f", `,"proxy":"ftp://h:1"`, `{"mode":"none"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad proxy: %d %s", resp.StatusCode, readBody(resp))
	}
}
