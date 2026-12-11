package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/store"
)

// 定时开窗的设置：开着时表达式、模型、时区都要有，表达式和时区要合法；保存后立即生效。预览给出接下来的 3 次运行时间。
func TestWindowOpenSettings(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	for _, bad := range []string{
		`{"window_open_enabled":true,"window_open_model":"m","window_open_timezone":"UTC"}`,
		`{"window_open_enabled":true,"window_open_cron":["0 8 * * *"],"window_open_timezone":"UTC"}`,
		`{"window_open_enabled":true,"window_open_cron":["0 8 * * *"],"window_open_model":"m"}`,
		`{"window_open_cron":["0 8 * *"]}`,
		`{"window_open_cron":["0 8 * * *","61 * * * *"]}`,
		`{"window_open_timezone":"Mars/Base"}`,
		`{"window_open_model":" m"}`,
	} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, bad); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d %s", bad, resp.StatusCode, readBody(resp))
		}
	}
	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil,
		`{"window_open_enabled":true,"window_open_cron":["0 8 * * *","30 13 * * 1-5"],"window_open_model":"mock-standard","window_open_timezone":"Asia/Shanghai"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save: %d %s", resp.StatusCode, readBody(resp))
	}
	readBody(resp)
	p := svc.relay.Policy().WindowOpen
	if !p.Enabled || len(p.Cron) != 2 || p.Model != "mock-standard" || p.Timezone != "Asia/Shanghai" {
		t.Fatalf("policy: %+v", p)
	}

	var preview struct {
		Next []int64 `json:"next"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/settings/scheduling/window-open-preview", nil,
		`{"cron":["0 8 * * *"],"timezone":"Asia/Shanghai"}`), &preview)
	sh, _ := time.LoadLocation("Asia/Shanghai")
	if len(preview.Next) != 3 {
		t.Fatalf("preview: %v", preview)
	}
	for i, ms := range preview.Next {
		at := time.UnixMilli(ms).In(sh)
		if at.Hour() != 8 || at.Minute() != 0 || (i > 0 && ms-preview.Next[i-1] != (24*time.Hour).Milliseconds()) {
			t.Fatalf("preview #%d: %s", i, at)
		}
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/settings/scheduling/window-open-preview", nil,
		`{"cron":["0 8 * *"],"timezone":"UTC"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad preview: %d", resp.StatusCode)
	}
}

// 重置后开窗按窗口设模型：和调度上限各改各的，空串取消；模型名不合法时 400。
func TestWindowOpenQuotaSetting(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)
	type account struct {
		ID            int64                         `json:"id"`
		QuotaSettings map[string]store.QuotaSetting `json:"quota_settings"`
	}
	list := func() account {
		t.Helper()
		var out struct {
			Accounts []account `json:"accounts"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &out)
		return out.Accounts[0]
	}
	ids := `"ids":[` + strconv.FormatInt(list().ID, 10) + `]`
	batch := func(body string, want int) {
		t.Helper()
		if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/batch", nil, body); resp.StatusCode != want {
			t.Fatalf("%s: want %d, got %d %s", body, want, resp.StatusCode, readBody(resp))
		}
	}
	batch(`{"action":"set_quota",`+ids+`,"quota":{"5 小时":{"limit":80,"open_model":"mock-standard"}}}`, http.StatusOK)
	batch(`{"action":"set_quota",`+ids+`,"quota":{"5 小时":{"limit":0}}}`, http.StatusOK)
	if s := list().QuotaSettings["5 小时"]; s.Limit != 0 || s.OpenModel != "mock-standard" {
		t.Fatalf("limit removed, open kept: %+v", s)
	}
	batch(`{"action":"set_quota",`+ids+`,"quota":{"5 小时":{"open_model":""}}}`, http.StatusOK)
	if s := list().QuotaSettings; len(s) != 0 {
		t.Fatalf("all removed: %+v", s)
	}
	batch(`{"action":"set_quota",`+ids+`,"quota":{"5 小时":{"open_model":" x"}}}`, http.StatusBadRequest)
}
