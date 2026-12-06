package ops

import (
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"
)

// 指标采样：每隔一段时间读一次本进程和主机的指标，最近的若干个点留在内存里画趋势，不落库。
// 读不到的指标（如非 Linux 没有主机指标）为 nil，页面上显示"不可用"，不显示 0。

// Process 是本进程的指标。
type Process struct {
	// CPUPercent 是两次采样之间进程用的 CPU 占可用核数（Cores）的百分比，第一次采样时没有。
	CPUPercent *float64 `json:"cpu_percent"`
	// RSS 是常驻内存（Linux、Windows 有），GoBytes 是 Go 运行时向系统要的内存（不含 SQLite 自己分配的）。
	RSS        *int64 `json:"rss"`
	GoBytes    int64  `json:"go_bytes"`
	HeapBytes  int64  `json:"heap_bytes"`
	Goroutines int    `json:"goroutines"`
	GCCycles   uint64 `json:"gc_cycles"`
	// FDs、FDLimit 是打开的文件（含网络连接）数和软上限，只有 Linux 有。
	FDs     *int   `json:"fds"`
	FDLimit *int64 `json:"fd_limit"`
	// Cores 是可用的核数：有 CPU 限额（容器、systemd）时按限额，否则是 CPU 数。
	Cores float64 `json:"cores"`
}

// Host 是主机的指标，只有 Linux 有。跑在容器里时是宿主机的数字，容器自己的限额见 Limits。
type Host struct {
	CPUs         int        `json:"cpus"`
	CPUPercent   *float64   `json:"cpu_percent"`
	Load         [3]float64 `json:"load"`
	MemTotal     int64      `json:"mem_total"`
	MemAvailable int64      `json:"mem_available"`
	SwapTotal    int64      `json:"swap_total"`
	SwapFree     int64      `json:"swap_free"`
}

// Limits 是 cgroup 给的限额（Docker 的 --memory、--cpus，systemd 的 MemoryMax、CPUQuota），没设的为 nil。
type Limits struct {
	MemLimit *int64 `json:"mem_limit"`
	// MemUsed 是 cgroup 记的内存用量去掉不活跃的文件缓存（和 docker stats 的算法一样）。
	MemUsed  *int64   `json:"mem_used"`
	CPULimit *float64 `json:"cpu_limit"`
}

// Disk 是数据目录所在磁盘的容量。Avail 是本进程能用的剩余空间（不含只留给 root 的部分）。
type Disk struct {
	Path  string `json:"path"`
	Total int64  `json:"total"`
	Avail int64  `json:"avail"`
}

// Snapshot 是最近一次采样。
type Snapshot struct {
	At      int64   `json:"at"`
	Process Process `json:"process"`
	Host    *Host   `json:"host,omitempty"`
	Limits  *Limits `json:"limits,omitempty"`
	Disk    *Disk   `json:"disk,omitempty"`
}

// Point 是趋势图上的一个点：进程 CPU、主机 CPU（百分比）和进程内存（有 RSS 用 RSS，否则用 GoBytes）。
type Point struct {
	At      int64    `json:"at"`
	CPU     *float64 `json:"cpu"`
	HostCPU *float64 `json:"host_cpu"`
	Mem     int64    `json:"mem"`
}

// Sampler 定时采样，最近 keep 个点留在内存里。用 NewSampler 构造，Run 跑采样循环。
type Sampler struct {
	dir      string
	interval time.Duration
	keep     int
	// onSample 在每次采样后调用（磁盘空间告警用），在采样协程里，要快。
	onSample func(Snapshot)

	mu      sync.Mutex
	last    Snapshot
	history []Point // 环形，next 是下一个写的位置
	next    int
	// 上一次采样的累计值，算两次之间的 CPU 占用。
	prevAt   time.Time
	prevProc time.Duration
	prevHost cpuTimes
	hasProc  bool
	hasHost  bool
}

// NewSampler 构造采样器：dataDir 是要看磁盘空间的数据目录，每 interval 采一次，留最近 keep 个点。
// onSample 可为 nil。
func NewSampler(dataDir string, interval time.Duration, keep int, onSample func(Snapshot)) *Sampler {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		dir = dataDir
	}
	return &Sampler{dir: dir, interval: interval, keep: keep, onSample: onSample}
}

// Interval 是采样间隔。
func (s *Sampler) Interval() time.Duration { return s.interval }

// Run 先采一次，之后每个间隔采一次，直到 stop 关闭。
func (s *Sampler) Run(stop <-chan struct{}) {
	s.Sample()
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.Sample()
		}
	}
}

// Sample 采一次并记下来，返回这次的结果。
func (s *Sampler) Sample() Snapshot {
	now := time.Now()
	snap := Snapshot{At: now.UnixMilli(), Process: runtimeProcess()}
	limits := readLimits()
	snap.Limits = limits
	snap.Process.Cores = float64(runtime.NumCPU())
	if limits != nil && limits.CPULimit != nil && *limits.CPULimit < snap.Process.Cores {
		snap.Process.Cores = *limits.CPULimit
	}
	cpu, cpuOK := processCPU()
	if rss, ok := processRSS(); ok {
		snap.Process.RSS = &rss
	}
	if n, limit, ok := processFDs(); ok {
		snap.Process.FDs = &n
		if limit > 0 {
			snap.Process.FDLimit = &limit
		}
	}
	host, hostCPU, hostOK := readHost()
	if total, avail, ok := diskUsage(s.dir); ok {
		snap.Disk = &Disk{Path: s.dir, Total: total, Avail: avail}
	}

	s.mu.Lock()
	elapsed := now.Sub(s.prevAt)
	if cpuOK {
		if s.hasProc && elapsed > 0 && snap.Process.Cores > 0 {
			v := clampPercent(float64(cpu-s.prevProc) / float64(elapsed) / snap.Process.Cores * 100)
			snap.Process.CPUPercent = &v
		}
		s.prevProc, s.hasProc = cpu, true
	}
	if hostOK {
		if s.hasHost && hostCPU.total > s.prevHost.total {
			dt := float64(hostCPU.total - s.prevHost.total)
			di := float64(hostCPU.idle - min(hostCPU.idle, s.prevHost.idle))
			v := clampPercent((1 - di/dt) * 100)
			host.CPUPercent = &v
		}
		s.prevHost, s.hasHost = hostCPU, true
		snap.Host = host
	}
	s.prevAt = now
	s.last = snap
	p := Point{At: snap.At, CPU: snap.Process.CPUPercent, Mem: snap.Process.GoBytes}
	if snap.Process.RSS != nil {
		p.Mem = *snap.Process.RSS
	}
	if snap.Host != nil {
		p.HostCPU = snap.Host.CPUPercent
	}
	if len(s.history) < s.keep {
		s.history = append(s.history, p)
	} else if s.keep > 0 {
		s.history[s.next] = p
		s.next = (s.next + 1) % s.keep
	}
	s.mu.Unlock()

	if s.onSample != nil {
		s.onSample(snap)
	}
	return snap
}

// Latest 返回最近一次采样和按时间排好的趋势点；还没采过时先采一次。
func (s *Sampler) Latest() (Snapshot, []Point) {
	s.mu.Lock()
	empty := s.last.At == 0
	s.mu.Unlock()
	if empty {
		s.Sample()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Point, 0, len(s.history))
	out = append(out, s.history[s.next:]...)
	out = append(out, s.history[:s.next]...)
	return s.last, out
}

// LatestDisk 返回最近一次采样的磁盘容量，没有时为 nil。
func (s *Sampler) LatestDisk() *Disk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last.Disk
}

func clampPercent(v float64) float64 {
	return min(max(v, 0), 100)
}

// runtimeProcess 读 Go 运行时的指标（各平台都有）。
func runtimeProcess() Process {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)
	p := Process{Goroutines: runtime.NumGoroutine()}
	if v := samples[0].Value; v.Kind() == metrics.KindUint64 {
		p.GoBytes = int64(v.Uint64())
	}
	if v := samples[1].Value; v.Kind() == metrics.KindUint64 {
		p.HeapBytes = int64(v.Uint64())
	}
	if v := samples[2].Value; v.Kind() == metrics.KindUint64 {
		p.GCCycles = v.Uint64()
	}
	return p
}
