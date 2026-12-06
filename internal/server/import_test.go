package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

type importResponse struct {
	Account struct {
		ID     int64  `json:"id"`
		Email  string `json:"email"`
		Status string `json:"status"`
	} `json:"account"`
	Created   bool `json:"created"`
	Reenabled bool `json:"reenabled"`
}

func postImport(t *testing.T, srv *httptest.Server, path, body string) importResponse {
	t.Helper()
	resp := doReq(t, srv, http.MethodPost, path, nil, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d body %s", path, resp.StatusCode, readBody(resp))
	}
	var out importResponse
	decode(t, resp, &out)
	return out
}

// 导入凭据：适配先向上游核对（取额度和目录），新账号建账号（带邮箱、套餐、额度、目录）；同一个账号重复导入更新凭据、
// 重新同步、不重复建；因凭据失效被停用的重新启用，手动停用的保持停用。上游拒绝时不建账号，格式不对返回 400。
func TestImportCredential(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	first := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"tok_a"}`)
	if !first.Created || first.Account.Email != "tok_a@example.com" || first.Account.Status != store.StatusEnabled {
		t.Fatalf("first import: %+v", first)
	}
	a, err := st.GetAccount(ctx, svc.enc, first.Account.ID)
	if err != nil || a.Identity != "tok_a" || a.Credential != "tok_a" || a.CredentialHint == "" || a.Plan != "Mock Pro" ||
		a.Tier != "pro" || a.QuotaJSON == "" || a.ModelsJSON == "" || a.SyncedAt == 0 {
		t.Fatalf("stored account: %+v %v", a, err)
	}

	if err := st.SetAccountStatus(ctx, a.ID, store.StatusDisabled, relay.ReasonUnauthorized); err != nil {
		t.Fatal(err)
	}
	again := postImport(t, srv, "/api/admin/accounts/import", `{"credential":" tok_a "}`)
	if again.Created || !again.Reenabled || again.Account.ID != first.Account.ID || again.Account.Status != store.StatusEnabled {
		t.Fatalf("reimport: %+v", again)
	}
	if err := st.SetAccountStatus(ctx, a.ID, store.StatusDisabled, ""); err != nil {
		t.Fatal(err)
	}
	if manual := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"tok_a"}`); manual.Reenabled || manual.Account.Status != store.StatusDisabled {
		t.Fatalf("manually disabled should stay disabled: %+v", manual)
	}

	up.FailControl("tok_bad", mockupstream.InvalidToken)
	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"credential":"tok_bad"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, relay.ReasonUnauthorized) {
		t.Fatalf("invalid credential: %d %s", resp.StatusCode, body)
	}
	up.FailControl("tok_banned", mockupstream.Banned)
	resp = doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"credential":"tok_banned"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "停用") {
		t.Fatalf("banned: %d %s", resp.StatusCode, body)
	}
	for bad, want := range map[string]string{`{"credential":" "}`: "请填写凭据", `{"credential":"two tokens"}`: "凭据格式不对"} {
		resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, bad)
		if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Fatalf("%s: %d %s", bad, resp.StatusCode, body)
		}
	}
	if list, _ := st.ListAccounts(ctx, svc.enc); len(list) != 1 {
		t.Fatalf("only one account should exist: %d", len(list))
	}
}

func TestBatchAccounts(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	var ids []int64
	for _, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		a := &store.Account{Email: email, Identity: "tok_" + email, Credential: "tok_" + email}
		if err := st.CreateAccount(ctx, svc.enc, a); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	if err := st.SetAccountStatus(ctx, ids[0], store.StatusDisabled, relay.ReasonUnauthorized); err != nil {
		t.Fatal(err)
	}
	batch := func(action string, ids []int64) (int, int64) {
		body, _ := json.Marshal(map[string]any{"action": action, "ids": ids})
		resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/batch", nil, string(body))
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, 0
		}
		var out struct {
			Affected int64 `json:"affected"`
		}
		decode(t, resp, &out)
		return resp.StatusCode, out.Affected
	}
	status := func(id int64) (string, string) {
		a, err := st.GetAccount(ctx, svc.enc, id)
		if err != nil {
			t.Fatal(err)
		}
		return a.Status, a.DisabledReason
	}

	if code, n := batch("disable", ids[1:]); code != http.StatusOK || n != 2 {
		t.Fatalf("disable: %d %d", code, n)
	}
	if s, _ := status(ids[2]); s != store.StatusDisabled {
		t.Fatalf("c status %s", s)
	}
	// 启用时清掉停用原因。
	if code, n := batch("enable", ids[:2]); code != http.StatusOK || n != 2 {
		t.Fatalf("enable: %d %d", code, n)
	}
	if s, reason := status(ids[0]); s != store.StatusEnabled || reason != "" {
		t.Fatalf("a after enable: %s %q", s, reason)
	}
	if code, n := batch("delete", []int64{ids[0], ids[2], 9999}); code != http.StatusOK || n != 2 {
		t.Fatalf("delete: %d %d", code, n)
	}
	if list, _ := st.ListAccounts(ctx, svc.enc); len(list) != 1 || list[0].ID != ids[1] {
		t.Fatalf("remaining: %v", list)
	}
	if code, _ := batch("sync", ids[1:2]); code != http.StatusBadRequest {
		t.Fatalf("unknown action: %d", code)
	}
	if code, _ := batch("enable", nil); code != http.StatusBadRequest {
		t.Fatalf("empty ids: %d", code)
	}
}

func TestTestAccountEndpoint(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	id := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1"}`).Account.ID
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/test"

	resp := doReq(t, srv, http.MethodPost, path, nil, `{"model":"mock-standard"}`)
	var res struct {
		OK     bool   `json:"ok"`
		Status int    `json:"status"`
		Reply  string `json:"reply"`
	}
	decode(t, resp, &res)
	if !res.OK || res.Status != http.StatusOK || res.Reply == "" {
		t.Fatalf("probe: %+v", res)
	}
	if resp := doReq(t, srv, http.MethodPost, path, nil, `{"model":"not-in-catalog"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown model: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/999/test", nil, `{"model":"mock-standard"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown account: %d", resp.StatusCode)
	}
}

// 手动同步：成功返回账号（套餐、额度更新）；凭据已失效时返回中文原因和 code=invalid_key，并停用账号，原因和请求链路一致。
func TestSyncAccount(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	id := postImport(t, srv, "/api/admin/accounts/import", `{"credential":"tok_1"}`).Account.ID
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/sync"

	up.SetPlan("tok_1", mockupstream.Plan{Name: "Mock Max", Tier: "ultra"})
	up.SetQuota("tok_1", mockupstream.Window{Name: "每周", Remaining: 0.3, Reset: time.Now().Add(time.Hour)})
	var synced struct {
		Account accountView `json:"account"`
	}
	decode(t, doReq(t, srv, http.MethodPost, path, nil, ""), &synced)
	if a := synced.Account; a.Plan != "Mock Max" || a.Tier != "ultra" || len(a.Quota) != 1 || a.Quota[0].Remaining != 0.3 || a.QuotaRefreshedAt == 0 {
		t.Fatalf("sync: %+v", synced.Account)
	}

	up.FailControl("tok_1", mockupstream.InvalidToken)
	resp := doReq(t, srv, http.MethodPost, path, nil, "")
	var out struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	decode(t, resp, &out)
	if resp.StatusCode != http.StatusBadRequest || out.Code != "invalid_key" || !strings.HasPrefix(out.Error, relay.ReasonUnauthorized) {
		t.Fatalf("invalid key sync: %d %+v", resp.StatusCode, out)
	}
	a, err := st.GetAccount(ctx, svc.enc, id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.StatusDisabled || a.DisabledReason != relay.ReasonUnauthorized {
		t.Fatalf("after invalid key sync: %s %q", a.Status, a.DisabledReason)
	}
}
