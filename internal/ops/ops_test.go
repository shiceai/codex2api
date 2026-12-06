package ops

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestParseProcStat(t *testing.T) {
	// 进程名带空格和括号，utime=1234、stime=56。
	s := "4321 (agy (2) api) S 1 4321 4321 0 -1 4194560 100 0 0 0 1234 56 0 0 20 0 12 0 100 0 0"
	u, st, ok := parseProcStat(s)
	if !ok || u != 1234 || st != 56 {
		t.Fatalf("got %d %d %v", u, st, ok)
	}
	if _, _, ok := parseProcStat("bad"); ok {
		t.Fatal("bad input parsed")
	}
}

func TestParseProcFiles(t *testing.T) {
	if n, ok := parseStatm("10000 2500 300 1 0 4000 0\n"); !ok || n != 2500 {
		t.Fatalf("statm: %d %v", n, ok)
	}
	limits := "Limit                     Soft Limit           Hard Limit           Units\n" +
		"Max open files            1048576              1048576              files\n"
	if n, ok := parseOpenFilesLimit(limits); !ok || n != 1048576 {
		t.Fatalf("limits: %d %v", n, ok)
	}
	if _, ok := parseOpenFilesLimit("Max open files            unlimited            unlimited            files\n"); ok {
		t.Fatal("unlimited parsed as a number")
	}
	cpu, ok := parseProcStatCPU("cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 1 2 3 4\n")
	if !ok || cpu.total != 1000 || cpu.idle != 850 {
		t.Fatalf("stat: %+v %v", cpu, ok)
	}
	m := parseMeminfo("MemTotal:        2000 kB\nMemAvailable:    500 kB\nHugePages_Total:       0\n")
	if m["MemTotal"] != 2000*1024 || m["MemAvailable"] != 500*1024 || m["HugePages_Total"] != 0 {
		t.Fatalf("meminfo: %v", m)
	}
	if l, ok := parseLoadavg("0.50 0.25 0.10 1/200 999\n"); !ok || l != [3]float64{0.5, 0.25, 0.1} {
		t.Fatalf("loadavg: %v %v", l, ok)
	}
}

func TestParseCgroup(t *testing.T) {
	v2, v1 := parseCgroupPaths("0::/system.slice/codex2api.service\n")
	if v2 != "/system.slice/codex2api.service" || len(v1) != 0 {
		t.Fatalf("v2: %q %v", v2, v1)
	}
	v2, v1 = parseCgroupPaths("12:memory:/docker/abc\n11:cpu,cpuacct:/docker/abc\n")
	if v2 != "" || v1["memory"] != "/docker/abc" || v1["cpuacct"] != "/docker/abc" {
		t.Fatalf("v1: %q %v", v2, v1)
	}
	if _, ok := parseCgroupLimit("max\n"); ok {
		t.Fatal("max parsed as a limit")
	}
	if _, ok := parseCgroupLimit("9223372036854771712\n"); ok {
		t.Fatal("v1 unlimited parsed as a limit")
	}
	if n, ok := parseCgroupLimit("536870912\n"); !ok || n != 512<<20 {
		t.Fatalf("limit: %d %v", n, ok)
	}
	if c, ok := parseCPUMax("150000 100000\n"); !ok || c != 1.5 {
		t.Fatalf("cpu.max: %v %v", c, ok)
	}
	if _, ok := parseCPUMax("max 100000\n"); ok {
		t.Fatal("cpu.max max parsed")
	}
	if _, ok := cpuQuota("-1", "100000"); ok {
		t.Fatal("v1 unlimited quota parsed")
	}
	if n := parseStatField("anon 100\ninactive_file 4096\nactive_file 8\n", "inactive_file"); n != 4096 {
		t.Fatalf("memory.stat: %d", n)
	}
}

func TestTaskRecords(t *testing.T) {
	var nilTask *Task
	nilTask.SetInterval(time.Minute)
	nilTask.Begin()("", nil) // nil 安全

	ts := NewTasks()
	task := ts.Add("price_sync")
	if ts.Add("price_sync") != task || ts.Get("price_sync") != task || ts.Get("nope") != nil {
		t.Fatal("registry lookup")
	}
	task.SetInterval(time.Hour)
	done := task.Begin()
	if !task.View().Running {
		t.Fatal("not running during Begin")
	}
	done("first", errors.New("boom"))
	done2 := task.Begin()
	done2("second", errors.New("boom again"))
	v := task.View()
	if v.Running || v.Runs != 2 || v.Failures != 2 || v.Streak != 2 || v.LastError != "boom again" || v.LastOKAt != 0 || v.IntervalMs != time.Hour.Milliseconds() {
		t.Fatalf("after failures: %+v", v)
	}
	task.Begin()("ok", nil)
	v = task.View()
	if v.Streak != 0 || v.Failures != 2 || v.LastError != "" || v.LastNote != "ok" || v.LastOKAt == 0 {
		t.Fatalf("after success: %+v", v)
	}
	// 已有运行记录时 Restore 不覆盖。
	task.Restore(time.Now().Add(-time.Hour), time.Second, "old", "")
	if task.View().LastNote != "ok" {
		t.Fatal("Restore overwrote a run")
	}
}

func TestTaskRestoreAndRun(t *testing.T) {
	ts := NewTasks()
	task := ts.Add("usage_purge")
	at := time.Now().Add(-time.Hour)
	task.Restore(at, 2*time.Second, "", "disk full")
	v := task.View()
	if v.LastAt != at.UnixMilli() || v.LastError != "disk full" || v.LastOKAt != 0 || v.Runs != 0 {
		t.Fatalf("restored: %+v", v)
	}
	if err := task.Run(context.Background()); err == nil {
		t.Fatal("run without a run func")
	}
	ran := 0
	task.SetRun(func(context.Context) error { ran++; return nil })
	if !task.View().CanRun {
		t.Fatal("CanRun false")
	}
	if err := task.Run(context.Background()); err != nil || ran != 1 {
		t.Fatalf("run: %v %d", err, ran)
	}
	task.SetDisabled("已关闭")
	if err := task.Run(context.Background()); err == nil || task.View().CanRun {
		t.Fatal("disabled task ran")
	}
	task.SetDisabled("")
	done := task.Begin()
	if err := task.Run(context.Background()); !errors.Is(err, ErrTaskRunning) {
		t.Fatalf("running: %v", err)
	}
	done("", nil)
}

func TestSamplerHistory(t *testing.T) {
	var seen int
	s := NewSampler(t.TempDir(), time.Second, 3, func(Snapshot) { seen++ })
	for range 5 {
		s.Sample()
		time.Sleep(2 * time.Millisecond)
	}
	snap, points := s.Latest()
	if seen != 5 || len(points) != 3 {
		t.Fatalf("seen %d, points %d", seen, len(points))
	}
	for i := 1; i < len(points); i++ {
		if points[i].At < points[i-1].At {
			t.Fatalf("points out of order: %+v", points)
		}
	}
	if points[2].At != snap.At {
		t.Fatal("latest point is not the last sample")
	}
	if snap.Process.Goroutines == 0 || snap.Process.GoBytes == 0 || snap.Process.Cores <= 0 {
		t.Fatalf("runtime metrics missing: %+v", snap.Process)
	}
}
