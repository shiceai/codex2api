package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/upgrade"
)

func TestDiskLevel(t *testing.T) {
	const gb = 1 << 30
	for _, c := range []struct {
		total, avail int64
		want         string
	}{
		{100 * gb, 50 * gb, checkOK},
		{100 * gb, 9 * gb, checkWarn},   // 不到 10%
		{5 * gb, gb - 1, checkWarn},     // 不到 1 GB
		{100 * gb, gb, checkError},      // 不到 2%
		{2 * gb, 100 << 20, checkError}, // 不到 200 MB
		{0, 0, checkOK},                 // 读不到容量
	} {
		if got := diskLevel(&ops.Disk{Total: c.total, Avail: c.avail}); got != c.want {
			t.Errorf("total %d avail %d: got %s, want %s", c.total, c.avail, got, c.want)
		}
	}
	if diskLevel(nil) != checkOK {
		t.Error("nil disk")
	}
	if got := bytesText(1536 << 20); got != "1.5 GB" {
		t.Errorf("bytesText: %s", got)
	}
}

type opsStatusResp struct {
	Checks  []opsCheck `json:"checks"`
	Service struct {
		Version string   `json:"version"`
		DataDir string   `json:"data_dir"`
		Addrs   []string `json:"addrs"`
	} `json:"service"`
	Metrics struct {
		Process struct {
			Goroutines int     `json:"goroutines"`
			Cores      float64 `json:"cores"`
		} `json:"process"`
	} `json:"metrics"`
	Storage opsStorageView `json:"storage"`
	History []ops.Point    `json:"history"`
}

func checkByID(checks []opsCheck, id string) opsCheck {
	for _, c := range checks {
		if c.ID == id {
			return c
		}
	}
	return opsCheck{}
}

// 运维页：体检、服务、存储和指标、后台任务。
func TestOpsAdmin(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	var st opsStatusResp
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/ops/status", nil, ""), &st)
	if len(st.Checks) != 10 || st.Service.DataDir == "" || st.Metrics.Process.Goroutines == 0 || st.Metrics.Process.Cores <= 0 || len(st.History) == 0 {
		t.Fatalf("status: %+v", st)
	}
	if c := checkByID(st.Checks, "client_version"); c.Level != checkOK || c.Detail != "还没查过官方版本" {
		t.Fatalf("client_version: %+v", c)
	}
	// 没有账号：错误；没开口令：警告；没配通知渠道、也没开封禁保护：提示。
	if c := checkByID(st.Checks, "accounts"); c.Level != checkError {
		t.Fatalf("accounts: %+v", c)
	}
	if c := checkByID(st.Checks, "admin_auth"); c.Level != checkWarn {
		t.Fatalf("admin_auth: %+v", c)
	}
	if c := checkByID(st.Checks, "notify"); c.Level != checkInfo {
		t.Fatalf("notify: %+v", c)
	}
	if c := checkByID(st.Checks, "database"); c.Level != checkOK {
		t.Fatalf("database: %+v", c)
	}

	// 开了封禁保护却没配通知渠道：警告。
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"tos_pause":true,"tos_pause_hours":2}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("开启封禁保护失败：%d %s", resp.StatusCode, readBody(resp))
	}
	postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-ops"}`)
	var checks struct {
		Checks []opsCheck `json:"checks"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/ops/checks", nil, ""), &checks)
	if c := checkByID(checks.Checks, "notify"); c.Level != checkWarn {
		t.Fatalf("notify with tos pause: %+v", c)
	}
	if c := checkByID(checks.Checks, "accounts"); c.Level != checkOK || c.Detail != "可用 1 个，共 1 个" {
		t.Fatalf("accounts after import: %+v", c)
	}

	// 存储：库文件大小、用量记录条数、保留设置、升级备份的合计、密钥在数据目录里（测试没配密钥环境变量）。
	if s := st.Storage; s.DBBytes == 0 || s.UsageRecords != 0 || !s.Retention.Enabled || s.Retention.Days != 90 || s.BackupBytes != 0 || !s.KeyFile {
		t.Fatalf("storage: %+v", s)
	}
	backups := upgrade.BackupDir(svc.cfg.DataDir)
	if err := os.MkdirAll(backups, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backups, "codex2api-before-v1.0.0.db"), make([]byte, 1234), 0o600); err != nil {
		t.Fatal(err)
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/ops/status", nil, ""), &st)
	if st.Storage.BackupBytes != 1234 {
		t.Fatalf("backup bytes: %+v", st.Storage)
	}

	var tasks struct {
		Tasks []ops.TaskView `json:"tasks"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/ops/tasks", nil, ""), &tasks)
	if len(tasks.Tasks) != len(taskOrder) {
		t.Fatalf("tasks: %+v", tasks.Tasks)
	}
	for i, v := range tasks.Tasks {
		if v.Name != taskOrder[i] {
			t.Fatalf("task order: %+v", tasks.Tasks)
		}
	}
	// 测试配置里关了价格同步和在线升级：停用的任务不能手动运行；不能手动运行的、不存在的任务报错。
	byName := map[string]ops.TaskView{}
	for _, v := range tasks.Tasks {
		byName[v.Name] = v
	}
	if v := byName[taskPriceSync]; v.Disabled == "" || v.CanRun {
		t.Fatalf("price sync: %+v", v)
	}
	if v := byName[taskUsagePurge]; v.Disabled != "" || v.CanRun || v.IntervalMs == 0 {
		t.Fatalf("usage purge: %+v", v)
	}
	for path, want := range map[string]int{
		"/api/admin/ops/tasks/" + taskPriceSync + "/run":  http.StatusBadRequest,
		"/api/admin/ops/tasks/" + taskUsagePurge + "/run": http.StatusBadRequest,
		"/api/admin/ops/tasks/nope/run":                   http.StatusNotFound,
	} {
		if resp := doReq(t, srv, http.MethodPost, path, nil, ""); resp.StatusCode != want {
			t.Fatalf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}

	// 手动清理用量记录也记进任务。
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/usage/retention/run", nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("purge: %d", resp.StatusCode)
	}
	if v := svc.tasks.Get(taskUsagePurge).View(); v.Runs != 1 || v.LastNote != "手动清理 90 天前的记录，删除 0 条" {
		t.Fatalf("purge task: %+v", v)
	}
}

// 磁盘空间不足时通知，同一件事每天最多一次。
func TestDiskLowNotify(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	// 服务一启动就按本机真实磁盘采样：本机剩余空间也不足时，采样已经发过一条（占了当天的限频），这里测不了。
	deadline := time.Now().Add(3 * time.Second)
	for svc.sampler.LatestDisk() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if d := svc.sampler.LatestDisk(); diskLevel(d) != checkOK {
		t.Skipf("本机磁盘剩余 %s，低于告警线", diskText(d))
	}
	hook := &hookServer{disk: true}
	hookSrv := httptest.NewServer(hook)
	defer hookSrv.Close()
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/notify/channels", nil, `{"name":"hook","type":"webhook","url":"`+hookSrv.URL+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("新增渠道失败：%d", resp.StatusCode)
	}
	svc.checkDiskSpace(&ops.Disk{Path: "/data", Total: 100 << 30, Avail: 50 << 30})
	low := &ops.Disk{Path: "/data", Total: 100 << 30, Avail: 5 << 30}
	svc.checkDiskSpace(low)
	svc.checkDiskSpace(low)
	if titles := hook.waitTitles(t, 1); len(titles) != 1 || titles[0] != "磁盘空间不足" {
		t.Fatalf("titles: %v", titles)
	}
}
