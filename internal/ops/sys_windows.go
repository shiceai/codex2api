package ops

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 有进程 CPU 时间、工作集（常驻内存）和磁盘空间；打开文件数、主机和 cgroup 指标不读。

func processCPU() (time.Duration, bool) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		return 0, false
	}
	// Filetime 是 100 纳秒为单位的计数。
	ticks := func(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	return time.Duration((ticks(kernel) + ticks(user)) * 100), true
}

// processMemoryCounters 对应 PROCESS_MEMORY_COUNTERS。
type processMemoryCounters struct {
	cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var procGetProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func processRSS() (int64, bool) {
	var c processMemoryCounters
	c.cb = uint32(unsafe.Sizeof(c))
	r, _, _ := procGetProcessMemoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&c)), uintptr(c.cb))
	if r == 0 {
		return 0, false
	}
	return int64(c.WorkingSetSize), true
}

func processFDs() (int, int64, bool) { return 0, 0, false }

func readHost() (*Host, cpuTimes, bool) { return nil, cpuTimes{}, false }

func readLimits() *Limits { return nil }

func diskUsage(dir string) (total, avail int64, ok bool) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, false
	}
	var free, all, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &all, &totalFree); err != nil {
		return 0, 0, false
	}
	return int64(all), int64(free), true
}
