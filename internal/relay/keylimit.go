package relay

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"
)

// KeyLimits 是 API Key 的请求限制（见 store.APIKeySettings），0 表示不限。
type KeyLimits struct {
	// Concurrency 是同时执行的请求上限。
	Concurrency int
	// RPM 是每分钟放行的请求数上限。
	RPM int
}

// rpmWindow 是每分钟请求数的统计窗口。
const rpmWindow = time.Minute

// keyLimiter 管每个 API Key 的并发和每分钟请求数，只在内存里。
//
// 并发算正在执行的请求：从放行到 Response.Close（流式读完）或生成失败返回，同一个请求里的换号重试不重复算；HTTP 一个
// 请求算一个，WebSocket 每个 response.create 算一个，空闲的连接不算。并发满了按到达先后排队，每个 Key 最多
// Policy.KeyQueue 个在等、最多等 Policy.KeyQueueWait，名额空出来时交给排在最前的；不排队或排不上时立即拒绝。
//
// 每分钟请求数算最近 60 秒放行的请求（排队的放行时才算），超了直接拒绝、不排队，Retry-After 是还要多久才有请求滑出窗口。
type keyLimiter struct {
	mu   sync.Mutex
	keys map[int64]*keyState
	now  func() time.Time
}

type keyState struct {
	running int
	// limit 是最近一次放行时的并发上限：Key 改了限制后，排队的按新的上限放行。
	limit   int
	waiters []*keyWaiter
	// admitted 是最近 60 秒放行的时间，从早到晚；只在设了每分钟请求数时记。
	admitted []time.Time
}

// keyWaiter 是排队中的请求：拿到名额时 granted 置为 true（running 已经替它加过）并关闭 ready。
type keyWaiter struct {
	ready   chan struct{}
	granted bool
}

// keyRejection 是被 Key 的限制拒绝：kind 是用量详情里的失败分类，err 是给客户端的错误。
type keyRejection struct {
	kind string
	err  *Error
}

func newKeyLimiter() *keyLimiter {
	return &keyLimiter{keys: map[int64]*keyState{}, now: time.Now}
}

// admit 取 Key 的一个执行名额。放行时返回归还名额的 release（重复调用无副作用）和排队等了多久；被拒绝时返回原因，
// 客户端在排队时断开返回 ctx 的错误。没有 Key（id 为 0）或没设限制时直接放行。
func (l *keyLimiter) admit(ctx context.Context, id int64, lim KeyLimits, queue int, wait time.Duration) (release func(), waited time.Duration, rej *keyRejection, err error) {
	if l == nil || id == 0 || (lim.Concurrency <= 0 && lim.RPM <= 0) {
		return func() {}, 0, nil, nil
	}
	start := l.now()
	l.mu.Lock()
	st := l.keys[id]
	if st == nil {
		st = &keyState{}
		l.keys[id] = st
	}
	st.limit = lim.Concurrency
	if rej := st.rate(lim.RPM, start); rej != nil {
		l.cleanup(id, st)
		l.mu.Unlock()
		return nil, 0, rej, nil
	}
	// 有人在排队时新来的不插队。
	if lim.Concurrency <= 0 || (st.running < lim.Concurrency && len(st.waiters) == 0) {
		st.running++
		st.record(lim.RPM, start)
		l.mu.Unlock()
		return l.releaser(id, st), 0, nil, nil
	}
	if queue <= 0 || wait <= 0 {
		l.mu.Unlock()
		return nil, 0, concurrencyRejection(fmt.Sprintf("API key concurrency limit reached (%d concurrent requests)", lim.Concurrency)), nil
	}
	if len(st.waiters) >= queue {
		l.mu.Unlock()
		return nil, 0, concurrencyRejection(fmt.Sprintf("API key concurrency limit reached (%d concurrent requests) and %d requests are already waiting",
			lim.Concurrency, len(st.waiters))), nil
	}
	w := &keyWaiter{ready: make(chan struct{})}
	st.waiters = append(st.waiters, w)
	l.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-w.ready:
	case <-timer.C:
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	waited = now.Sub(start)
	if !w.granted {
		st.remove(w)
		l.cleanup(id, st)
		if ctx.Err() != nil {
			return nil, waited, nil, ctx.Err()
		}
		return nil, waited, concurrencyRejection(fmt.Sprintf("API key concurrency limit reached (%d concurrent requests), no slot within %s",
			lim.Concurrency, wait.Round(time.Second))), nil
	}
	// 拿到了名额，但客户端已经断开或者这时每分钟请求数满了：名额交给下一个。
	if ctx.Err() != nil {
		st.running--
		l.handOff(st)
		l.cleanup(id, st)
		return nil, waited, nil, ctx.Err()
	}
	if rej := st.rate(lim.RPM, now); rej != nil {
		st.running--
		l.handOff(st)
		l.cleanup(id, st)
		return nil, waited, rej, nil
	}
	st.record(lim.RPM, now)
	return l.releaser(id, st), waited, nil, nil
}

// releaser 返回归还一个名额的函数：并发减一，名额交给排在最前的。
func (l *keyLimiter) releaser(id int64, st *keyState) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			st.running--
			l.handOff(st)
			l.cleanup(id, st)
		})
	}
}

// handOff 在并发上限内把名额交给排队的请求。调用方持有 mu。
func (l *keyLimiter) handOff(st *keyState) {
	for len(st.waiters) > 0 && (st.limit <= 0 || st.running < st.limit) {
		w := st.waiters[0]
		st.waiters = st.waiters[1:]
		w.granted = true
		st.running++
		close(w.ready)
	}
}

// cleanup 在 Key 没有执行中、排队中的请求，也没有窗口内的放行记录时丢掉它的状态。调用方持有 mu。
func (l *keyLimiter) cleanup(id int64, st *keyState) {
	st.prune(l.now())
	if st.running == 0 && len(st.waiters) == 0 && len(st.admitted) == 0 && l.keys[id] == st {
		delete(l.keys, id)
	}
}

// remove 把没拿到名额的请求移出队列。
func (st *keyState) remove(w *keyWaiter) {
	for i, x := range st.waiters {
		if x == w {
			st.waiters = append(st.waiters[:i], st.waiters[i+1:]...)
			return
		}
	}
}

// prune 丢掉滑出窗口的放行记录。
func (st *keyState) prune(now time.Time) {
	i := 0
	for i < len(st.admitted) && now.Sub(st.admitted[i]) >= rpmWindow {
		i++
	}
	st.admitted = st.admitted[i:]
}

// rate 检查每分钟请求数，满了时返回拒绝，Retry-After 是还要多久有请求滑出窗口（上限调低时要滑出好几个）。
func (st *keyState) rate(rpm int, now time.Time) *keyRejection {
	if rpm <= 0 {
		return nil
	}
	st.prune(now)
	if len(st.admitted) < rpm {
		return nil
	}
	after := st.admitted[len(st.admitted)-rpm].Add(rpmWindow).Sub(now)
	after = time.Duration(math.Ceil(after.Seconds())) * time.Second
	return &keyRejection{kind: KindKeyRate, err: &Error{Status: http.StatusTooManyRequests, Code: "RESOURCE_EXHAUSTED",
		Message: fmt.Sprintf("API key rate limit reached (%d requests per minute)", rpm), RetryAfter: max(after, time.Second)}}
}

// record 记一次放行（设了每分钟请求数时）。
func (st *keyState) record(rpm int, now time.Time) {
	if rpm > 0 {
		st.admitted = append(st.admitted, now)
	}
}

func concurrencyRejection(msg string) *keyRejection {
	return &keyRejection{kind: KindKeyConcurrency, err: &Error{Status: http.StatusTooManyRequests, Code: "RESOURCE_EXHAUSTED", Message: msg}}
}
