package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/config"
	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 上游适配实现了 VersionChecker 时有"官方版本检查"任务：能立即运行，结果和失败记进任务。
func TestHubVersionCheck(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	v := svc.tasks.Get(taskHubVersion).View()
	if v.IntervalMs != hubVersionCheckInterval.Milliseconds() || !v.CanRun || v.Runs != 0 {
		t.Fatalf("task: %+v", v)
	}
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/ops/tasks/"+taskHubVersion+"/run", nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("run: %d %s", resp.StatusCode, readBody(resp))
	}
	if v := svc.tasks.Get(taskHubVersion).View(); v.Runs != 1 || v.LastError != "" || v.LastNote != "官方最新 "+mockupstream.DefaultClientVersion {
		t.Fatalf("after run: %+v", v)
	}

	ctx := context.Background()
	saved, ok, err := st.GetSetting(ctx, settingHubVersion)
	if err != nil || !ok || !strings.Contains(saved, `"version":"`+mockupstream.DefaultClientVersion+`"`) {
		t.Fatalf("saved: %q %v %v", saved, ok, err)
	}

	// 查不到时任务记失败，落库的结果不变。
	up.SetClientVersion("")
	if err := svc.runHubCheck(ctx); err == nil {
		t.Fatal("want error")
	}
	if v := svc.tasks.Get(taskHubVersion).View(); v.Runs != 2 || v.Failures != 1 || v.LastError == "" || v.LastNote != "" {
		t.Fatalf("after failure: %+v", v)
	}
	if again, _, _ := st.GetSetting(ctx, settingHubVersion); again != saved {
		t.Fatalf("saved after failure: %q", again)
	}

	// 重启：落库的版本交还给适配，后台任务显示上次的结果。
	adapter := &mockupstream.Adapter{}
	svc2, err := NewService(ctx, svc.cfg, st, svc.enc, adapter)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close(ctx)
	if adapter.ClientVersion() != mockupstream.DefaultClientVersion {
		t.Fatalf("restored version: %q", adapter.ClientVersion())
	}
	if v := svc2.tasks.Get(taskHubVersion).View(); v.Runs != 0 || v.LastNote != "官方最新 "+mockupstream.DefaultClientVersion || v.LastOKAt == 0 {
		t.Fatalf("restored task: %+v", v)
	}
}

// 适配没实现 VersionChecker 时没有这个任务。
func TestHubVersionCheckAbsent(t *testing.T) {
	dir := t.TempDir()
	enc, err := cryptox.New([]byte("test-key-material"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	mock := httptest.NewServer(mockupstream.NewServer())
	defer mock.Close()
	// 只露出 upstream.Upstream 的方法，藏起 CheckVersion。
	up := struct{ upstream.Upstream }{&mockupstream.Adapter{Base: mock.URL}}
	svc, err := NewService(context.Background(), config.Config{DataDir: dir, AllowNoAdminAuth: true}, st, enc, up)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer svc.Close(ctx)
	if svc.tasks.Get(taskHubVersion) != nil {
		t.Fatal("hub version task registered without a VersionChecker")
	}
	for _, v := range svc.tasks.Views() {
		if v.Name == taskHubVersion {
			t.Fatalf("tasks: %+v", svc.tasks.Views())
		}
	}
}
