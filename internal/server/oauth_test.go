package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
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
		resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/oauth/start", nil, `{"account_id":`+jsonInt(acc.Account.ID)+`}`)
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

func jsonInt(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}
