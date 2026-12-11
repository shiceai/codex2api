package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/shiceai/codex2api/internal/store"
)

// 调度上限：批量设置按窗口合并，账号列表带上设置和到了上限的窗口（状态算冷却中），到了上限的账号不派请求，取消后恢复；
// 取值超出范围 400。
func TestQuotaCapAdmin(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)
	type account struct {
		ID            int64                         `json:"id"`
		State         string                        `json:"state"`
		QuotaSettings map[string]store.QuotaSetting `json:"quota_settings"`
		QuotaCapped   []string                      `json:"quota_capped"`
	}
	list := func() account {
		t.Helper()
		var out struct {
			Accounts []account `json:"accounts"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &out)
		return out.Accounts[0]
	}
	a := list()
	if len(a.QuotaSettings) != 0 || len(a.QuotaCapped) != 0 || a.State != "ok" {
		t.Fatalf("initial: %+v", a)
	}
	batch := func(body string, want int) {
		t.Helper()
		if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/batch", nil, body); resp.StatusCode != want {
			t.Fatalf("%s: want %d, got %d %s", body, want, resp.StatusCode, readBody(resp))
		}
	}
	generate := func() int {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, `{"model":"mock-standard","input":"hi"}`)
		readBody(resp)
		return resp.StatusCode
	}
	ids := `"ids":[` + strconv.FormatInt(a.ID, 10) + `]`
	// 模拟上游的额度：5 小时用了 10%，每周用了 25%。
	batch(`{"action":"set_quota",`+ids+`,"quota":{"5 小时":{"limit":50}}}`, http.StatusOK)
	batch(`{"action":"set_quota",`+ids+`,"quota":{"每周":{"limit":20}}}`, http.StatusOK)
	a = list()
	if a.QuotaSettings["5 小时"].Limit != 50 || a.QuotaSettings["每周"].Limit != 20 || len(a.QuotaCapped) != 1 ||
		a.QuotaCapped[0] != "每周" || a.State != "cooling" {
		t.Fatalf("capped: %+v", a)
	}
	if code := generate(); code == http.StatusOK {
		t.Fatal("capped account should not serve")
	}
	batch(`{"action":"set_quota",`+ids+`,"quota":{"每周":{"limit":0}}}`, http.StatusOK)
	a = list()
	if len(a.QuotaSettings) != 1 || len(a.QuotaCapped) != 0 || a.State != "ok" {
		t.Fatalf("cap removed: %+v", a)
	}
	if code := generate(); code != http.StatusOK {
		t.Fatalf("after removing the cap: %d", code)
	}
	for _, body := range []string{
		`{"action":"set_quota",` + ids + `,"quota":{"每周":{"limit":101}}}`,
		`{"action":"set_quota",` + ids + `,"quota":{}}`,
		`{"action":"set_quota",` + ids + `,"quota":{"":{"limit":5}}}`,
	} {
		batch(body, http.StatusBadRequest)
	}
}
