package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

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

// 导入 API Key：先查额度和目录确认能用，新 Key 建账号（带邮箱、订阅）；同一个 Key 重复导入重新同步、不重复建；
// 因 Key 无效被停用的重新启用，手动停用的保持停用。Key 无效时不建账号，格式不对返回 400。
func TestImportKey(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	first := postImport(t, srv, "/api/admin/accounts/import", `{"api_key":"ksk_a"}`)
	if !first.Created || first.Account.Email != "ksk_a@example.com" || first.Account.Status != store.StatusEnabled {
		t.Fatalf("first import: %+v", first)
	}
	a, err := st.GetAccount(ctx, svc.enc, first.Account.ID)
	if err != nil || a.APIKey != "ksk_a" || a.SubscriptionJSON == "" || a.Region != "us-east-1" {
		t.Fatalf("stored account: %+v %v", a, err)
	}

	if err := st.SetAccountStatus(ctx, a.ID, store.StatusDisabled, relay.ReasonInvalidKey); err != nil {
		t.Fatal(err)
	}
	again := postImport(t, srv, "/api/admin/accounts/import", `{"api_key":" ksk_a "}`)
	if again.Created || !again.Reenabled || again.Account.ID != first.Account.ID || again.Account.Status != store.StatusEnabled {
		t.Fatalf("reimport: %+v", again)
	}
	if err := st.SetAccountStatus(ctx, a.ID, store.StatusDisabled, ""); err != nil {
		t.Fatal(err)
	}
	if manual := postImport(t, srv, "/api/admin/accounts/import", `{"api_key":"ksk_a"}`); manual.Reenabled || manual.Account.Status != store.StatusDisabled {
		t.Fatalf("manually disabled should stay disabled: %+v", manual)
	}

	up.FailControl("ksk_bad", mockupstream.InvalidKey)
	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"api_key":"ksk_bad"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "API Key 无效") {
		t.Fatalf("invalid key: %d %s", resp.StatusCode, body)
	}
	for _, bad := range []string{`{"api_key":""}`, `{"api_key":"two keys"}`} {
		if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, bad); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, resp.StatusCode)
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
		a := &store.Account{Email: email, APIKey: "ksk_" + email, MachineID: "m-" + email}
		if err := st.CreateAccount(ctx, svc.enc, a); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	if err := st.SetAccountStatus(ctx, ids[0], store.StatusDisabled, relay.ReasonInvalidKey); err != nil {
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
	id := postImport(t, srv, "/api/admin/accounts/import", `{"api_key":"rt-1"}`).Account.ID
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/test"

	resp := doReq(t, srv, http.MethodPost, path, nil, `{"model":"claude-sonnet-4.5"}`)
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
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/999/test", nil, `{"model":"claude-sonnet-4.5"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown account: %d", resp.StatusCode)
	}
}

// 手动同步：成功返回账号；Key 已失效时返回中文原因和 code=invalid_key，并停用账号，原因和请求链路一致。
func TestSyncAccount(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	id := postImport(t, srv, "/api/admin/accounts/import", `{"api_key":"ksk_1"}`).Account.ID
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/sync"

	up.SetUsage("ksk_1", mockupstream.Usage{Title: "KIRO POWER", Used: 1, Limit: 10000})
	var synced struct {
		Account accountView `json:"account"`
	}
	decode(t, doReq(t, srv, http.MethodPost, path, nil, ""), &synced)
	if s := synced.Account.Subscription; s == nil || s.Title != "KIRO POWER" || s.Tier != "ultra" || s.Credits == nil || s.Credits.Limit != 10000 {
		t.Fatalf("sync: %+v", synced.Account.Subscription)
	}

	up.FailControl("ksk_1", mockupstream.InvalidKey)
	resp := doReq(t, srv, http.MethodPost, path, nil, "")
	var out struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	decode(t, resp, &out)
	if resp.StatusCode != http.StatusBadRequest || out.Code != "invalid_key" || !strings.HasPrefix(out.Error, relay.ReasonInvalidKey) {
		t.Fatalf("invalid key sync: %d %+v", resp.StatusCode, out)
	}
	a, err := st.GetAccount(ctx, svc.enc, id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.StatusDisabled || a.DisabledReason != relay.ReasonInvalidKey {
		t.Fatalf("after invalid key sync: %s %q", a.Status, a.DisabledReason)
	}
}
