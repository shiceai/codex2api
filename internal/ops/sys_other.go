//go:build !linux && !darwin && !windows

package ops

import "time"

// 其他平台只有 Go 运行时的指标。

func processCPU() (time.Duration, bool) { return 0, false }

func processRSS() (int64, bool) { return 0, false }

func processFDs() (int, int64, bool) { return 0, 0, false }

func readHost() (*Host, cpuTimes, bool) { return nil, cpuTimes{}, false }

func readLimits() *Limits { return nil }

func diskUsage(string) (total, avail int64, ok bool) { return 0, 0, false }
