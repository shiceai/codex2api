package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 登录添加账号：打开授权链接（假上游直接跳回回调地址），把跳转后的地址粘贴回来完成添加。state 对不上时会话保留，
// 可以重新粘贴；会话只能用一次；取消授权、换凭据失败后会话作废，返回 code=oauth_restart 让管理端换新链接。
func TestOAuthLogin(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	start := func(body string) (id, callback string) {
		t.Helper()
		resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/start", nil, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("start: %d %s", resp.StatusCode, readBody(resp))
		}
		var out struct {
			SessionID string `json:"session_id"`
			AuthURL   string `json:"auth_url"`
			ExpiresAt int64  `json:"expires_at"`
		}
		decode(t, resp, &out)
		if out.SessionID == "" || out.ExpiresAt == 0 {
			t.Fatalf("start: %+v", out)
		}
		// 浏览器打开授权页：假上游直接跳回回调地址
		noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		page, err := noRedirect.Get(out.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		page.Body.Close()
		callback = page.Header.Get("Location")
		if !strings.HasPrefix(callback, mockupstream.RedirectURI+"?") {
			t.Fatalf("authorize redirect: %d %q", page.StatusCode, callback)
		}
		return out.SessionID, callback
	}
	complete := func(id, callback string) *http.Response {
		body, _ := json.Marshal(map[string]string{"session_id": id, "callback_url": callback})
		return doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/complete", nil, string(body))
	}
	restart := func(resp *http.Response) bool {
		var out struct {
			Code string `json:"code"`
		}
		decode(t, resp, &out)
		return out.Code == codeOAuthRestart
	}

	id, callback := start("")
	u, _ := url.Parse(callback)
	q := u.Query()
	// state 对不上：拒绝，会话保留，可以重新粘贴
	if resp := complete(id, mockupstream.RedirectURI+"?state=other&code="+q.Get("code")); resp.StatusCode != http.StatusBadRequest || restart(resp) {
		t.Fatalf("wrong state should keep the session: %d", resp.StatusCode)
	}
	// 只粘贴了问号后面的部分也行
	resp := complete(id, "?"+u.RawQuery)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %d %s", resp.StatusCode, readBody(resp))
	}
	var out importResponse
	decode(t, resp, &out)
	if !out.Created || out.Account.Email != "oauth_1@example.com" {
		t.Fatalf("complete result: %+v", out)
	}
	if a, err := st.GetAccount(context.Background(), svc.enc, out.Account.ID); err != nil || a.Identity != "oauth_1" {
		t.Fatalf("stored account: %+v %v", a, err)
	}
	// 会话只能用一次
	if resp := complete(id, callback); resp.StatusCode != http.StatusBadRequest || !restart(resp) {
		t.Fatalf("reuse: %d", resp.StatusCode)
	}

	// 取消授权：会话作废
	id, callback = start("")
	u, _ = url.Parse(callback)
	if resp := complete(id, mockupstream.RedirectURI+"?error=access_denied&state="+u.Query().Get("state")); resp.StatusCode != http.StatusBadRequest || !restart(resp) {
		t.Fatalf("denied: %d", resp.StatusCode)
	}
	if resp := complete(id, callback); resp.StatusCode != http.StatusBadRequest || !restart(resp) {
		t.Fatalf("after denied: %d", resp.StatusCode)
	}

	// 授权码换不到凭据（上游拒绝）：会话作废，不建账号
	id, callback = start("")
	u, _ = url.Parse(callback)
	if resp := complete(id, mockupstream.RedirectURI+"?code=code_bad&state="+u.Query().Get("state")); resp.StatusCode != http.StatusBadGateway || !restart(resp) {
		t.Fatalf("bad code: %d", resp.StatusCode)
	}
	if list, _ := st.ListAccounts(context.Background(), svc.enc); len(list) != 1 {
		t.Fatalf("accounts after failures: %d", len(list))
	}
}

// 重新授权：带 account_id 开始，登录的必须是同一个上游账号，换上新凭据并重新启用（凭据失效被停用的）；登录了别的
// 账号时拒绝，原账号不动，也不新建。账号不存在时 404。
func TestOAuthReauthorize(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	acc := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"tok_r"}`)
	if err := st.SetAccountStatus(ctx, acc.Account.ID, store.StatusDisabled, relay.ReasonUnauthorized); err != nil {
		t.Fatal(err)
	}
	reauth := func(login string) *http.Response {
		t.Helper()
		return reauthorize(t, srv, up, acc.Account.ID, login)
	}

	if resp := reauth("tok_other"); resp.StatusCode != http.StatusBadRequest || !strings.Contains(readBody(resp), "不是要重新授权的这个账号") {
		t.Fatalf("other account: %d", resp.StatusCode)
	}
	if list, _ := st.ListAccounts(ctx, svc.enc); len(list) != 1 || list[0].Status != store.StatusDisabled {
		t.Fatalf("other account should change nothing: %+v", list)
	}
	resp := reauth("tok_r")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reauthorize: %d %s", resp.StatusCode, readBody(resp))
	}
	var out importResponse
	decode(t, resp, &out)
	if out.Created || !out.Reenabled || out.Account.ID != acc.Account.ID || out.Account.Status != store.StatusEnabled {
		t.Fatalf("reauthorize result: %+v", out)
	}

	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/start", nil, `{"account_id":999}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing account: %d", resp.StatusCode)
	}
}

// reauthorize 走一遍重新授权：开始（带 account_id）、模拟上游按 login 登录后跳回、把回调地址粘贴回来。
func reauthorize(t *testing.T, srv *httptest.Server, up *mockupstream.Server, id int64, login string) *http.Response {
	t.Helper()
	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/start", nil, `{"account_id":`+jsonInt(id)+`}`)
	var s struct {
		SessionID string `json:"session_id"`
		AuthURL   string `json:"auth_url"`
	}
	decode(t, resp, &s)
	up.NextLogin(login)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	page, err := noRedirect.Get(s.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	body, _ := json.Marshal(map[string]string{"session_id": s.SessionID, "callback_url": page.Header.Get("Location")})
	return doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/complete", nil, string(body))
}

// routeRecorder 包着模拟适配，记下每次取出网指纹时的账号设置，以及 Exchange、Import 收到的设置和当时是否已按它取过指纹
// （"设置|是否"），用来核对导入、登录添加、重新授权的出网身份（TLS 指纹和请求头）出自同一个画像。
type routeRecorder struct {
	*mockupstream.Adapter
	mu        sync.Mutex
	fps       []string
	exchanged []string
	imported  []string
}

func (f *routeRecorder) Fingerprints(acc upstream.Account) (http, ws *outbound.Fingerprint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fps = append(f.fps, acc.Settings)
	return nil, nil
}

func (f *routeRecorder) note(list *[]string, settings string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	routed := "false"
	if slices.Contains(f.fps, settings) {
		routed = "true"
	}
	*list = append(*list, settings+"|"+routed)
}

func (f *routeRecorder) last(list *[]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*list) == 0 {
		return ""
	}
	return (*list)[len(*list)-1]
}

func (f *routeRecorder) Exchange(ctx context.Context, hc *http.Client, code, verifier, session, settings string) (string, error) {
	f.note(&f.exchanged, settings)
	return f.Adapter.Exchange(ctx, hc, code, verifier, session, settings)
}

func (f *routeRecorder) Import(ctx context.Context, hc *http.Client, raw, settings string) (*upstream.Imported, error) {
	f.note(&f.imported, settings)
	return f.Adapter.Import(ctx, hc, raw, settings)
}

// 导入新账号按默认画像（空设置）出网；重新授权时出网指纹和传给适配的设置都是目标账号自己的画像。
func TestImportRouteFollowsProfile(t *testing.T) {
	up := mockupstream.NewServer()
	mock := httptest.NewServer(up)
	defer mock.Close()
	rec := &routeRecorder{Adapter: &mockupstream.Adapter{Base: mock.URL}}
	svc, st := newTestServiceUp(t, rec)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	acc := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"tok_p"}`)
	if got := rec.last(&rec.imported); got != "|true" {
		t.Fatalf("新账号导入应按默认画像出网：%q", got)
	}
	// 号池快照里还是空设置，后台取指纹不会带上 windows-cli；这之后出现的 windows-cli 只能来自重新授权。
	if err := st.SetAccountUpstreamSettings(ctx, acc.Account.ID, "windows-cli"); err != nil {
		t.Fatal(err)
	}
	if resp := reauthorize(t, srv, up, acc.Account.ID, "tok_p"); resp.StatusCode != http.StatusOK {
		t.Fatalf("reauthorize: %d %s", resp.StatusCode, readBody(resp))
	}
	if got := rec.last(&rec.exchanged); got != "windows-cli|true" {
		t.Fatalf("重新授权换凭据应按账号的画像出网：%q", got)
	}
	if got := rec.last(&rec.imported); got != "windows-cli|true" {
		t.Fatalf("重新授权导入应按账号的画像出网：%q", got)
	}
}

func jsonInt(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}
