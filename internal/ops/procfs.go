package ops

import (
	"strconv"
	"strings"
)

// Linux /proc 和 cgroup 文件的解析。放在不带构建约束的文件里，各平台都能跑测试；读文件在 sys_linux.go。

// parseProcStat 取 /proc/self/stat 的 utime、stime（时钟滴答）。进程名在括号里、可能含空格，从最后一个 ")" 之后切；
// 之后第一个是第 3 个字段，utime、stime 是第 14、15 个。
func parseProcStat(s string) (utime, stime uint64, ok bool) {
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 13 {
		return 0, 0, false
	}
	u, err1 := strconv.ParseUint(f[11], 10, 64)
	st, err2 := strconv.ParseUint(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return u, st, true
}

// parseStatm 取 /proc/self/statm 的常驻内存页数（第 2 个字段）。
func parseStatm(s string) (pages int64, ok bool) {
	f := strings.Fields(s)
	if len(f) < 2 {
		return 0, false
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	return n, err == nil
}

// parseOpenFilesLimit 取 /proc/self/limits 里"Max open files"的软限制，unlimited 时 ok 为 false。
func parseOpenFilesLimit(s string) (int64, bool) {
	for line := range strings.SplitSeq(s, "\n") {
		if !strings.HasPrefix(line, "Max open files") {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(line, "Max open files"))
		if len(f) == 0 {
			return 0, false
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		return n, err == nil
	}
	return 0, false
}

// cpuTimes 是 /proc/stat 第一行（所有 CPU 合计）的时钟滴答：total 是 user 到 steal 八项之和（guest 已含在 user 里），
// idle 含 iowait。
type cpuTimes struct {
	total, idle uint64
}

// parseProcStatCPU 解析 /proc/stat 的 "cpu " 那一行。
func parseProcStatCPU(s string) (cpuTimes, bool) {
	line, _, _ := strings.Cut(s, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return cpuTimes{}, false
	}
	var v [8]uint64
	for i := 0; i < len(v) && i+1 < len(f); i++ {
		n, err := strconv.ParseUint(f[i+1], 10, 64)
		if err != nil {
			return cpuTimes{}, false
		}
		v[i] = n
	}
	var t cpuTimes
	for _, n := range v {
		t.total += n
	}
	t.idle = v[3] + v[4]
	return t, true
}

// parseMeminfo 解析 /proc/meminfo，返回各项的字节数（文件里是 kB）。
func parseMeminfo(s string) map[string]int64 {
	out := map[string]int64{}
	for line := range strings.SplitSeq(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		out[strings.TrimSpace(k)] = n
	}
	return out
}

// parseLoadavg 取 /proc/loadavg 的 1、5、15 分钟平均负载。
func parseLoadavg(s string) ([3]float64, bool) {
	var out [3]float64
	f := strings.Fields(s)
	if len(f) < 3 {
		return out, false
	}
	for i := range out {
		n, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// parseCgroupPaths 解析 /proc/self/cgroup：v2 是 "0::" 那一行的路径，v1 是各控制器（memory、cpu 等）的路径。
func parseCgroupPaths(s string) (v2 string, v1 map[string]string) {
	v1 = map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2 = parts[2]
			continue
		}
		for c := range strings.SplitSeq(parts[1], ",") {
			v1[c] = parts[2]
		}
	}
	return v2, v1
}

// parseCgroupLimit 解析内存上限（memory.max 或 v1 的 memory.limit_in_bytes）。"max"、v1 的超大值表示不限，ok 为 false。
func parseCgroupLimit(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n >= 1<<62 {
		return 0, false
	}
	return n, true
}

// parseCPUMax 解析 v2 的 cpu.max（"配额 周期"，配额为 max 表示不限），返回可用的核数。
func parseCPUMax(s string) (float64, bool) {
	f := strings.Fields(s)
	if len(f) != 2 || f[0] == "max" {
		return 0, false
	}
	return cpuQuota(f[0], f[1])
}

// cpuQuota 把配额、周期（微秒）换成核数，配额为 -1（v1 的不限）或无效时 ok 为 false。
func cpuQuota(quota, period string) (float64, bool) {
	q, err1 := strconv.ParseFloat(strings.TrimSpace(quota), 64)
	p, err2 := strconv.ParseFloat(strings.TrimSpace(period), 64)
	if err1 != nil || err2 != nil || q <= 0 || p <= 0 {
		return 0, false
	}
	return q / p, true
}

// parseStatField 取 memory.stat 里某一项的值（如 inactive_file），没有时为 0。
func parseStatField(s, key string) int64 {
	for line := range strings.SplitSeq(s, "\n") {
		k, v, ok := strings.Cut(line, " ")
		if ok && k == key {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}
