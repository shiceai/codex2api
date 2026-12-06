package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// 检测被停用的账号：已恢复的启用并清掉原因；仍被停用的保持停用，不重复告警、不暂停号池（开着封禁保护）；
// 手动停用的不检测、不启用。模拟上游按 API Key 区分账号，邮箱是 Key@example.com。
func TestRecheckBanned(t *testing.T) {
	up := mockupstream.New()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	hook := &hookServer{}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"tos_pause":true,"tos_pause_hours":2}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("开启封禁保护失败：%d %s", resp.StatusCode, readBody(resp))
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}

	ctx := context.Background()
	ids := map[string]int64{}
	for _, k := range []string{"ksk_free", "ksk_still", "ksk_manual"} {
		ids[k] = importTestAccount(t, srv, k)
	}
	for k, reason := range map[string]string{"ksk_free": relay.ReasonSuspended, "ksk_still": relay.ReasonSuspended, "ksk_manual": ""} {
		if err := st.SetAccountStatus(ctx, ids[k], store.StatusDisabled, reason); err != nil {
			t.Fatal(err)
		}
	}
	up.Script("ksk_still", mockupstream.Suspended)

	var out struct {
		Results []recheckResult `json:"results"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/accounts/recheck-banned", nil, ""), &out)
	got := map[int64]recheckResult{}
	for _, r := range out.Results {
		got[r.ID] = r
	}
	if len(got) != 2 {
		t.Fatalf("只应检测 2 个被停用的账号：%+v", out.Results)
	}
	if r := got[ids["ksk_free"]]; r.Result != recheckUnbanned || r.Model != "claude-haiku-4.5" || r.Email != "ksk_free@example.com" {
		t.Fatalf("ksk_free 应已恢复、用 Haiku 检测：%+v", r)
	}
	if r := got[ids["ksk_still"]]; r.Result != recheckBanned || r.Status != http.StatusForbidden {
		t.Fatalf("ksk_still 应仍被停用：%+v", r)
	}
	if gen, _ := up.Calls("ksk_manual"); gen != 0 {
		t.Fatalf("手动停用的账号不应检测：%d", gen)
	}

	status := func(k string) (string, string) {
		a, err := st.GetAccount(ctx, svc.enc, ids[k])
		if err != nil {
			t.Fatal(err)
		}
		return a.Status, a.DisabledReason
	}
	if s, reason := status("ksk_free"); s != store.StatusEnabled || reason != "" {
		t.Fatalf("ksk_free 应已启用并清掉原因：%s %q", s, reason)
	}
	if s, reason := status("ksk_still"); s != store.StatusDisabled || reason != relay.ReasonSuspended {
		t.Fatalf("ksk_still 应保持停用：%s %q", s, reason)
	}
	if s, _ := status("ksk_manual"); s != store.StatusDisabled {
		t.Fatalf("手动停用的账号不应被启用：%s", s)
	}

	// 仍被停用的不重复告警、不暂停号池。告警是异步发的，等一会儿再看。
	time.Sleep(300 * time.Millisecond)
	if titles := hook.titles(); len(titles) != 0 {
		t.Fatalf("仍被停用的账号不应再告警：%v", titles)
	}
	var live struct {
		PoolPause *poolPauseView `json:"pool_pause"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/live", nil, ""), &live)
	if live.PoolPause != nil {
		t.Fatalf("仍被停用的账号不应让号池暂停：%+v", live.PoolPause)
	}
}

func TestRecheckModelFor(t *testing.T) {
	ids := func(list ...string) []kiro.ModelInfo {
		out := make([]kiro.ModelInfo, len(list))
		for i, id := range list {
			out[i] = kiro.ModelInfo{ID: id}
		}
		return out
	}
	cases := []struct {
		catalog []kiro.ModelInfo
		want    string
	}{
		{ids("claude-sonnet-5.5", "claude-haiku-4.5", "claude-opus-5.5"), "claude-haiku-4.5"},
		{ids("claude-haiku-5.5", "claude-haiku-4.5"), "claude-haiku-4.5"},
		{ids("claude-sonnet-5.5", "auto"), ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := recheckModelFor(c.catalog); got != c.want {
			t.Errorf("recheckModelFor(%v) = %q, want %q", c.catalog, got, c.want)
		}
	}
}
