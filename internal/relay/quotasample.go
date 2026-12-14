package relay

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度读数：额度预测要知道"额度用掉多少时网关跑了多少用量"，号池里只有账号当前的额度，所以每次看到额度（响应头
// 带来的、后台刷新的）时，账号级、窗口至少 7 天的额度窗口已用比例变了 1 个百分点以上、或换了一轮（重置时间变了）
// 就记一条读数落库（见 store.QuotaSample），一轮里每个窗口最多百来条。没变的也记下看到的时间（只在内存），额度预测
// 拿它当当前读数的时间。

const (
	// sampleMinPeriod 是记读数的窗口的最短长度：短窗口（5 小时）不预测。
	sampleMinPeriod = 7 * 24 * time.Hour
	// sampleStep 是已用比例变了多少才记一条。
	sampleStep = 0.01
	// sampleResetSlack 是重置时间差多少以内算同一轮（按剩余秒数推算的重置时间会抖）。
	sampleResetSlack = 10 * time.Minute
)

// sampleWindow 报告窗口要不要记读数：账号级、够长、知道重置时间。
func sampleWindow(w upstream.QuotaWindow) bool {
	return len(w.Models) == 0 && w.Period >= sampleMinPeriod && !w.Reset.IsZero()
}

type sampleKey struct {
	account int64
	period  time.Duration
}

// sampleState 是一个窗口上次落库的读数和最近一次看到额度的时间。
type sampleState struct {
	remaining float64
	reset     time.Time
	seen      time.Time
}

// quotaSamples 记各账号各窗口上次落库的读数，wg 等后台的写库做完（Close 时）。
type quotaSamples struct {
	mu   sync.Mutex
	last map[sampleKey]sampleState
	wg   sync.WaitGroup
}

func newQuotaSamples() *quotaSamples {
	return &quotaSamples{last: map[sampleKey]sampleState{}}
}

// observe 记下账号这次看到的额度，返回要落库的读数。
func (q *quotaSamples) observe(accountID int64, windows []upstream.QuotaWindow, now time.Time) []store.QuotaSample {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []store.QuotaSample
	for _, w := range windows {
		if !sampleWindow(w) {
			continue
		}
		k := sampleKey{accountID, w.Period}
		st, ok := q.last[k]
		st.seen = now
		if !ok || abs(w.Remaining-st.remaining) >= sampleStep-1e-9 || abs(w.Reset.Sub(st.reset)) > sampleResetSlack {
			st.remaining, st.reset = w.Remaining, w.Reset
			out = append(out, store.QuotaSample{AccountID: accountID, PeriodMs: w.Period.Milliseconds(),
				ObservedAt: now.UnixMilli(), Remaining: w.Remaining, ResetAt: w.Reset.UnixMilli()})
		}
		q.last[k] = st
	}
	return out
}

// seenAt 返回这个窗口最近一次看到额度的时间（本进程里），没看到过时 ok 为 false。
func (q *quotaSamples) seenAt(accountID int64, period time.Duration) (time.Time, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	st, ok := q.last[sampleKey{accountID, period}]
	return st.seen, ok
}

// forget 丢掉账号上次落库的读数（写库失败时），下次看到额度时重新记。
func (q *quotaSamples) forget(accountID int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k := range q.last {
		if k.account == accountID {
			delete(q.last, k)
		}
	}
}

// close 等后台的写库做完，ctx 到期则不再等。
func (q *quotaSamples) close(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// noteQuotaSamples 记下账号这次看到的额度，有要落库的读数时写库；async 时在后台写（请求链路上用）。
func (r *Relay) noteQuotaSamples(ctx context.Context, accountID int64, windows []upstream.QuotaWindow, now time.Time, async bool) {
	samples := r.samples.observe(accountID, windows, now)
	if len(samples) == 0 {
		return
	}
	save := func(ctx context.Context) {
		if err := r.store.AddQuotaSamples(ctx, samples); err != nil {
			r.samples.forget(accountID)
			slog.WarnContext(ctx, "保存额度读数失败", "account_id", accountID, "err", err)
		}
	}
	if !async {
		save(ctx)
		return
	}
	r.samples.wg.Add(1)
	go func() {
		defer r.samples.wg.Done()
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaHeaderTimeout)
		defer cancel()
		save(wctx)
	}()
}

func abs[T ~int64 | ~float64](v T) T {
	if v < 0 {
		return -v
	}
	return v
}
