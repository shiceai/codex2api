// Package ops 是管理端"运维"页的数据来源：后台任务的运行情况、进程和主机指标采样（最近一小时留在内存里）、
// 数据目录所在磁盘的容量。只读本进程和操作系统的状态，不读库、不出网。
package ops

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrTaskRunning 表示任务正在运行，不能再手动运行一次。
var ErrTaskRunning = errors.New("任务正在运行，稍后再试")

// Task 记一个后台任务（额度刷新、价格同步等）的运行情况，只在内存里，重启后从头记。
// 各后台循环每次真正干活时调用 Begin，结束时调用返回的函数；只是醒来看一眼、没到时间的不记。
// 记录用的方法（Set*、Restore、Begin）对 nil 安全：没接登记的（测试里）照常运行。
type Task struct {
	name string

	mu       sync.Mutex
	interval time.Duration
	disabled string
	running  bool
	start    time.Time
	duration time.Duration
	err      string
	note     string
	okAt     time.Time
	next     time.Time
	runs     int
	failures int
	streak   int // 连续失败次数
	run      func(ctx context.Context) error
}

// TaskView 是任务给管理端的形态，时间是 Unix 毫秒，没有时为 0。
type TaskView struct {
	Name string `json:"name"`
	// IntervalMs 是多久干一次活，0 表示不定期。
	IntervalMs int64 `json:"interval_ms"`
	// Disabled 非空时任务不运行，是原因（如"已关闭在线升级"）。
	Disabled string `json:"disabled,omitempty"`
	Running  bool   `json:"running"`
	// LastAt、LastDurationMs、LastError、LastNote 是最近一次运行的开始时间、用时、失败原因（成功为空）、结果说明。
	LastAt         int64  `json:"last_at"`
	LastDurationMs int64  `json:"last_duration_ms"`
	LastError      string `json:"last_error,omitempty"`
	LastNote       string `json:"last_note,omitempty"`
	// LastOKAt 是最近一次成功的开始时间。
	LastOKAt int64 `json:"last_ok_at"`
	// NextAt 是下次检查的时间：到时看是否需要运行。
	NextAt int64 `json:"next_at"`
	// Runs、Failures 是启动以来的运行和失败次数，Streak 是连续失败次数。
	Runs     int  `json:"runs"`
	Failures int  `json:"failures"`
	Streak   int  `json:"streak"`
	CanRun   bool `json:"can_run"`
}

// SetInterval 设置多久干一次活（只用来显示）。
func (t *Task) SetInterval(d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.interval = d
	t.mu.Unlock()
}

// SetDisabled 标记任务不运行及原因，空字符串表示照常运行。
func (t *Task) SetDisabled(reason string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.disabled = reason
	t.mu.Unlock()
}

// SetNext 记下次检查的时间。
func (t *Task) SetNext(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.next = at
	t.mu.Unlock()
}

// SetRun 设置管理端"立即运行"调用的函数。run 自己会调用 Begin 记录这次运行。
func (t *Task) SetRun(run func(ctx context.Context) error) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.run = run
	t.mu.Unlock()
}

// Restore 用上次进程留下的结果（如落库的清理结果）填最近一次运行，启动后页面上不至于是空的。
// 已经有运行记录时不覆盖。
func (t *Task) Restore(at time.Time, duration time.Duration, note, errMsg string) {
	if t == nil || at.IsZero() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runs > 0 || !t.start.IsZero() {
		return
	}
	t.start, t.duration, t.note, t.err = at, duration, note, errMsg
	if errMsg == "" {
		t.okAt = at
	}
}

// Begin 记一次运行开始，返回结束时调用的函数：note 是结果说明（如"测试 3 个代理"），err 非空记为失败。
func (t *Task) Begin() func(note string, err error) {
	if t == nil {
		return func(string, error) {}
	}
	start := time.Now()
	t.mu.Lock()
	t.running = true
	t.mu.Unlock()
	return func(note string, err error) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.running = false
		t.start, t.duration, t.note, t.err = start, time.Since(start), note, ""
		t.runs++
		if err != nil {
			t.err = err.Error()
			t.failures++
			t.streak++
			return
		}
		t.okAt = start
		t.streak = 0
	}
}

// Run 立即运行一次（管理端手动），任务没设运行函数、停用或正在运行时报错。
func (t *Task) Run(ctx context.Context) error {
	t.mu.Lock()
	run, disabled, running := t.run, t.disabled, t.running
	t.mu.Unlock()
	switch {
	case run == nil:
		return errors.New("这个任务不能手动运行")
	case disabled != "":
		return errors.New(disabled)
	case running:
		return ErrTaskRunning
	}
	return run(ctx)
}

// View 返回任务的当前情况。
func (t *Task) View() TaskView {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TaskView{
		Name:           t.name,
		IntervalMs:     t.interval.Milliseconds(),
		Disabled:       t.disabled,
		Running:        t.running,
		LastAt:         unixMilli(t.start),
		LastDurationMs: t.duration.Milliseconds(),
		LastError:      t.err,
		LastNote:       t.note,
		LastOKAt:       unixMilli(t.okAt),
		NextAt:         unixMilli(t.next),
		Runs:           t.runs,
		Failures:       t.failures,
		Streak:         t.streak,
		CanRun:         t.run != nil && t.disabled == "",
	}
}

func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// Tasks 是登记的后台任务，按登记顺序列出。
type Tasks struct {
	mu    sync.Mutex
	list  []*Task
	names map[string]*Task
}

// NewTasks 构造空的任务登记。
func NewTasks() *Tasks { return &Tasks{names: map[string]*Task{}} }

// Add 登记一个任务；同名的返回已登记的那个。
func (ts *Tasks) Add(name string) *Task {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if t, ok := ts.names[name]; ok {
		return t
	}
	t := &Task{name: name}
	ts.list = append(ts.list, t)
	ts.names[name] = t
	return t
}

// Get 按名称取任务，没有时为 nil。
func (ts *Tasks) Get(name string) *Task {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.names[name]
}

// Views 返回所有任务的当前情况。
func (ts *Tasks) Views() []TaskView {
	ts.mu.Lock()
	list := append([]*Task(nil), ts.list...)
	ts.mu.Unlock()
	out := make([]TaskView, len(list))
	for i, t := range list {
		out[i] = t.View()
	}
	return out
}
