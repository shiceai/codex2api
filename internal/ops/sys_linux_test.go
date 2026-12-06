package ops

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeRoots 把 /proc 和 cgroup 指到临时目录，files 的键是相对两者的路径（proc/... 或 cgroup/...）。
func fakeRoots(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldProc, oldCgroup := procRoot, cgroupRoot
	procRoot, cgroupRoot = filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup")
	t.Cleanup(func() { procRoot, cgroupRoot = oldProc, oldCgroup })
}

const testMeminfo = "MemTotal:        4194304 kB\nMemAvailable:    1048576 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n"

func TestLimitsV2Service(t *testing.T) {
	// systemd 服务：限额在服务自己的 cgroup 上。
	fakeRoots(t, map[string]string{
		"proc/self/cgroup":          "0::/system.slice/codex2api.service\n",
		"proc/meminfo":              testMeminfo,
		"cgroup/cgroup.controllers": "cpu memory",
		"cgroup/system.slice/codex2api.service/memory.max":     "536870912\n",
		"cgroup/system.slice/codex2api.service/memory.current": "300000000\n",
		"cgroup/system.slice/codex2api.service/memory.stat":    "anon 1\ninactive_file 100000000\n",
		"cgroup/system.slice/codex2api.service/cpu.max":        "max 100000\n",
	})
	l := readLimits()
	if l == nil || l.MemLimit == nil || *l.MemLimit != 512<<20 || l.MemUsed == nil || *l.MemUsed != 200000000 || l.CPULimit != nil {
		t.Fatalf("limits: %+v", l)
	}
}

func TestLimitsV2ContainerRoot(t *testing.T) {
	// 容器（cgroup 命名空间）：路径是 /，文件在根上；内存上限比主机内存大时等于没限。
	fakeRoots(t, map[string]string{
		"proc/self/cgroup":          "0::/\n",
		"proc/meminfo":              testMeminfo,
		"cgroup/cgroup.controllers": "cpu memory",
		"cgroup/memory.max":         "8589934592\n",
		"cgroup/cpu.max":            "200000 100000\n",
	})
	l := readLimits()
	if l == nil || l.MemLimit != nil || l.CPULimit == nil || *l.CPULimit != 2 {
		t.Fatalf("limits: %+v", l)
	}
}

func TestLimitsV1AndNone(t *testing.T) {
	fakeRoots(t, map[string]string{
		"proc/self/cgroup":                    "4:memory:/docker/abc\n3:cpu,cpuacct:/docker/abc\n",
		"proc/meminfo":                        testMeminfo,
		"cgroup/memory/memory.limit_in_bytes": "1073741824\n",
		"cgroup/memory/memory.usage_in_bytes": "1000\n",
		"cgroup/cpu/cpu.cfs_quota_us":         "-1\n",
		"cgroup/cpu/cpu.cfs_period_us":        "100000\n",
	})
	l := readLimits()
	if l == nil || l.MemLimit == nil || *l.MemLimit != 1<<30 || *l.MemUsed != 1000 || l.CPULimit != nil {
		t.Fatalf("v1 limits: %+v", l)
	}

	fakeRoots(t, map[string]string{
		"proc/self/cgroup":          "0::/user.slice\n",
		"cgroup/cgroup.controllers": "cpu memory",
	})
	if l := readLimits(); l != nil {
		t.Fatalf("no limits: %+v", l)
	}
}

func TestReadHostAndProcess(t *testing.T) {
	fakeRoots(t, map[string]string{
		"proc/stat":        "cpu  100 0 50 800 50 0 0 0 0 0\n",
		"proc/meminfo":     testMeminfo,
		"proc/loadavg":     "0.50 0.25 0.10 1/200 999\n",
		"proc/self/stat":   "1 (codex2api) S 1 1 1 0 -1 0 0 0 0 0 250 50 0 0 20 0 1 0 1 0 0",
		"proc/self/statm":  "100 10 0 0 0 0 0\n",
		"proc/self/limits": "Max open files            1024                 4096                 files\n",
		"proc/self/fd/0":   "",
		"proc/self/fd/1":   "",
	})
	h, cpu, ok := readHost()
	if !ok || cpu.total != 1000 || h.MemTotal != 4<<30 || h.MemAvailable != 1<<30 || h.Load[0] != 0.5 {
		t.Fatalf("host: %+v %+v %v", h, cpu, ok)
	}
	if d, ok := processCPU(); !ok || d.Seconds() != 3 {
		t.Fatalf("process cpu: %v %v", d, ok)
	}
	if n, ok := processRSS(); !ok || n != 10*int64(os.Getpagesize()) {
		t.Fatalf("rss: %d %v", n, ok)
	}
	if n, limit, ok := processFDs(); !ok || n != 2 || limit != 1024 {
		t.Fatalf("fds: %d %d %v", n, limit, ok)
	}
}
