package ops

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Linux 从 /proc 和 cgroup 读指标。根目录可替换，测试时指向假的目录树。
var (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup"
)

// clockTick 是 /proc 里 CPU 时间的单位（USER_HZ），各架构的 Linux 都是 100。
const clockTick = time.Second / 100

func readFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func processCPU() (time.Duration, bool) {
	s, ok := readFile(filepath.Join(procRoot, "self", "stat"))
	if !ok {
		return 0, false
	}
	u, st, ok := parseProcStat(s)
	if !ok {
		return 0, false
	}
	return time.Duration(u+st) * clockTick, true
}

func processRSS() (int64, bool) {
	s, ok := readFile(filepath.Join(procRoot, "self", "statm"))
	if !ok {
		return 0, false
	}
	pages, ok := parseStatm(s)
	if !ok {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

func processFDs() (int, int64, bool) {
	entries, err := os.ReadDir(filepath.Join(procRoot, "self", "fd"))
	if err != nil {
		return 0, 0, false
	}
	var limit int64
	if s, ok := readFile(filepath.Join(procRoot, "self", "limits")); ok {
		limit, _ = parseOpenFilesLimit(s)
	}
	return len(entries), limit, true
}

func readHost() (*Host, cpuTimes, bool) {
	stat, ok := readFile(filepath.Join(procRoot, "stat"))
	if !ok {
		return nil, cpuTimes{}, false
	}
	cpu, ok := parseProcStatCPU(stat)
	if !ok {
		return nil, cpuTimes{}, false
	}
	h := &Host{CPUs: runtime.NumCPU()}
	if s, ok := readFile(filepath.Join(procRoot, "meminfo")); ok {
		m := parseMeminfo(s)
		h.MemTotal, h.MemAvailable = m["MemTotal"], m["MemAvailable"]
		h.SwapTotal, h.SwapFree = m["SwapTotal"], m["SwapFree"]
	}
	if s, ok := readFile(filepath.Join(procRoot, "loadavg")); ok {
		h.Load, _ = parseLoadavg(s)
	}
	return h, cpu, true
}

// readLimits 读本进程所在 cgroup 的内存、CPU 限额，都没设时为 nil。cgroup 路径先按 /proc/self/cgroup 找
// （systemd 服务的限额在服务自己的 cgroup 上），找不到时用挂载点根目录（容器里通常把自己的 cgroup 挂在根上）。
func readLimits() *Limits {
	s, ok := readFile(filepath.Join(procRoot, "self", "cgroup"))
	if !ok {
		return nil
	}
	v2, v1 := parseCgroupPaths(s)
	var l Limits
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err == nil {
		dir := cgroupDir(cgroupRoot, v2, "memory.max")
		if limit, ok := parseCgroupLimit(readOr(filepath.Join(dir, "memory.max"))); ok {
			l.MemLimit = &limit
			l.MemUsed = memUsed(dir, "memory.current", "inactive_file")
		}
		dir = cgroupDir(cgroupRoot, v2, "cpu.max")
		if cores, ok := parseCPUMax(readOr(filepath.Join(dir, "cpu.max"))); ok {
			l.CPULimit = &cores
		}
	} else {
		mem := cgroupDir(filepath.Join(cgroupRoot, "memory"), v1["memory"], "memory.limit_in_bytes")
		if limit, ok := parseCgroupLimit(readOr(filepath.Join(mem, "memory.limit_in_bytes"))); ok {
			l.MemLimit = &limit
			l.MemUsed = memUsed(mem, "memory.usage_in_bytes", "total_inactive_file")
		}
		cpu := cgroupDir(filepath.Join(cgroupRoot, "cpu"), v1["cpu"], "cpu.cfs_quota_us")
		if cores, ok := cpuQuota(readOr(filepath.Join(cpu, "cpu.cfs_quota_us")), readOr(filepath.Join(cpu, "cpu.cfs_period_us"))); ok {
			l.CPULimit = &cores
		}
	}
	// 内存上限比主机内存还大等于没限。
	if l.MemLimit != nil {
		if s, ok := readFile(filepath.Join(procRoot, "meminfo")); ok {
			if total := parseMeminfo(s)["MemTotal"]; total > 0 && *l.MemLimit >= total {
				l.MemLimit, l.MemUsed = nil, nil
			}
		}
	}
	if l.MemLimit == nil && l.CPULimit == nil {
		return nil
	}
	return &l
}

// cgroupDir 返回 root 下 path 对应、且有 file 的目录；没有时退回 root。
func cgroupDir(root, path, file string) string {
	if path != "" && path != "/" {
		dir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
		if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
			return dir
		}
	}
	return root
}

func memUsed(dir, usageFile, inactiveKey string) *int64 {
	used, ok := parseCgroupLimit(readOr(filepath.Join(dir, usageFile)))
	if !ok {
		return nil
	}
	used -= min(used, parseStatField(readOr(filepath.Join(dir, "memory.stat")), inactiveKey))
	return &used
}

func readOr(path string) string {
	s, _ := readFile(path)
	return s
}
