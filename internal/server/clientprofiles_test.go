package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// fakeProfiler 是测试用的 upstream.ClientProfiler：三个画像，账号设置里直接存画像 ID（省掉 JSON 包装）。
type fakeProfiler struct{ def string }

func (f *fakeProfiler) ClientProfiles() []upstream.ClientProfile {
	return []upstream.ClientProfile{
		{ID: "linux-cli", Label: "Linux · CLI", UserAgent: "ua-linux"},
		{ID: "windows-cli", Label: "Windows · CLI", UserAgent: "ua-windows"},
		{ID: "macos-cli", Label: "macOS · CLI", UserAgent: "ua-macos"},
	}
}

func (f *fakeProfiler) DefaultProfile() string {
	if f.def == "" {
		return "linux-cli"
	}
	return f.def
}

func (f *fakeProfiler) SetDefaultProfile(id string) error {
	if !f.known(id) {
		return fmt.Errorf("未知客户端画像 %q", id)
	}
	f.def = id
	return nil
}

func (f *fakeProfiler) AccountProfile(settings string) string { return settings }

func (f *fakeProfiler) SetAccountProfile(_, id string) (string, error) {
	if id != "" && !f.known(id) {
		return "", fmt.Errorf("未知客户端画像 %q", id)
	}
	return id, nil
}

func (f *fakeProfiler) known(id string) bool {
	for _, p := range f.ClientProfiles() {
		if p.ID == id {
			return true
		}
	}
	return false
}

func TestClientProfiles(t *testing.T) {
	svc, _ := newTestService(t)
	svc.profiles = &fakeProfiler{}
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)

	var got struct {
		Profiles []clientProfileView `json:"profiles"`
		Default  string              `json:"default"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/client-profiles", nil, ""), &got)
	if len(got.Profiles) != 3 || got.Default != "linux-cli" {
		t.Fatalf("画像列表不对：%+v", got)
	}
	if got.Profiles[1].UserAgent != "ua-windows" {
		t.Fatalf("画像应带上 UA：%+v", got.Profiles[1])
	}

	// 改全局默认。
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/client-profiles", nil, `{"default":"windows-cli"}`), &got)
	if got.Default != "windows-cli" {
		t.Fatalf("默认应改为 windows-cli：%+v", got)
	}
	if v, _, _ := svc.store.GetSetting(t.Context(), settingClientProfileDefault); v != "windows-cli" {
		t.Fatalf("默认应落库，实际 %q", v)
	}
	// 认不出的画像应拒绝。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/client-profiles", nil, `{"default":"nope"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("未知默认画像应 400，实际 %d", resp.StatusCode)
	}

	// 按账号覆盖画像。
	var list struct {
		Accounts []accountView `json:"accounts"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
	id := strconv.FormatInt(list.Accounts[0].ID, 10)
	if list.Accounts[0].Profile != "" {
		t.Fatalf("新账号应无覆盖：%+v", list.Accounts[0])
	}
	var updated struct {
		Account accountView `json:"account"`
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"profile":"macos-cli"}`), &updated)
	if updated.Account.Profile != "macos-cli" {
		t.Fatalf("应覆盖为 macos-cli：%+v", updated.Account)
	}
	// 认不出的画像应拒绝。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"profile":"nope"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("未知覆盖画像应 400，实际 %d", resp.StatusCode)
	}
	// 清除覆盖（空串）。
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"profile":""}`), &updated)
	if updated.Account.Profile != "" {
		t.Fatalf("空串应清除覆盖：%+v", updated.Account)
	}
}

// TestClientProfilesAbsent 核对适配没有画像时：列表为空、改默认 400、账号设置不接受 profile。
func TestClientProfilesAbsent(t *testing.T) {
	svc, _ := newTestService(t) // mock 上游没实现 ClientProfiler
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)

	var got struct {
		Profiles []clientProfileView `json:"profiles"`
		Default  string              `json:"default"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/client-profiles", nil, ""), &got)
	if len(got.Profiles) != 0 || got.Default != "" {
		t.Fatalf("没有画像时应为空：%+v", got)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/client-profiles", nil, `{"default":"x"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("没有画像时改默认应 400，实际 %d", resp.StatusCode)
	}
	var list struct {
		Accounts []accountView `json:"accounts"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
	id := strconv.FormatInt(list.Accounts[0].ID, 10)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"profile":"x"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("没有画像时设 profile 应 400，实际 %d", resp.StatusCode)
	}
}
