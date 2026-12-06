package ops

import (
	"syscall"
	"time"
)

// macOS 只有进程 CPU 时间（getrusage）；常驻内存、打开文件数、主机和 cgroup 指标不读。

func processCPU() (time.Duration, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano()), true
}

func processRSS() (int64, bool) { return 0, false }

func processFDs() (int, int64, bool) { return 0, 0, false }

func readHost() (*Host, cpuTimes, bool) { return nil, cpuTimes{}, false }

func readLimits() *Limits { return nil }
