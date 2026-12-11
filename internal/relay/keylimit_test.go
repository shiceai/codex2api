package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
)

// 没有 Key、没设限制时直接放行，不留状态。
func TestKeyLimiterUnlimited(t *testing.T) {
	l := newKeyLimiter()
	for _, c := range []struct {
		id  int64
		lim KeyLimits
	}{{0, KeyLimits{Concurrency: 1, RPM: 1}}, {1, KeyLimits{}}} {
		for range 3 {
			release, _, rej, err := l.admit(context.Background(), c.id, c.lim, 0, 0)
			if rej != nil || err != nil {
				t.Fatalf("%+v: rejected %+v %v", c, rej, err)
			}
			release()
		}
	}
	var nilLimiter *keyLimiter
	if _, _, rej, err := nilLimiter.admit(context.Background(), 1, KeyLimits{Concurrency: 1}, 0, 0); rej != nil || err != nil {
		t.Fatalf("nil limiter: %+v %v", rej, err)
	}
	if len(l.keys) != 0 {
		t.Fatalf("state kept: %v", l.keys)
	}
}

// 并发满了、不排队时立即拒绝；归还后能再取，重复归还不多还。
func TestKeyLimiterConcurrencyNoQueue(t *testing.T) {
	l := newKeyLimiter()
	lim := KeyLimits{Concurrency: 2}
	r1, _, _, _ := l.admit(context.Background(), 1, lim, 0, time.Second)
	r2, _, _, _ := l.admit(context.Background(), 1, lim, 0, time.Second)
	_, _, rej, _ := l.admit(context.Background(), 1, lim, 0, time.Second)
	if rej == nil || rej.kind != KindKeyConcurrency || rej.err.Status != http.StatusTooManyRequests || rej.err.RetryAfter != 0 {
		t.Fatalf("third request: %+v", rej)
	}
	// 别的 Key 不受影响。
	if _, _, rej, _ := l.admit(context.Background(), 2, lim, 0, time.Second); rej != nil {
		t.Fatalf("other key: %+v", rej)
	}
	r1()
	r1()
	r3, _, rej, _ := l.admit(context.Background(), 1, lim, 0, time.Second)
	if rej != nil {
		t.Fatalf("after release: %+v", rej)
	}
	if _, _, rej, _ := l.admit(context.Background(), 1, lim, 0, time.Second); rej == nil {
		t.Fatal("double release freed two slots")
	}
	r2()
	r3()
	if l.keys[1] != nil {
		t.Fatalf("state kept: %+v", l.keys[1])
	}
}

// 并发满了排队：按到达先后拿到名额，排满了的立即拒绝，等不到的超时拒绝，排队时断开的返回 ctx 的错误。
func TestKeyLimiterQueue(t *testing.T) {
	l := newKeyLimiter()
	lim := KeyLimits{Concurrency: 1}
	hold, _, _, _ := l.admit(context.Background(), 1, lim, 2, time.Second)

	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	releases := make(chan func(), 2)
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, waited, rej, err := l.admit(context.Background(), 1, lim, 2, time.Second)
			if rej != nil || err != nil || waited <= 0 {
				t.Errorf("waiter %d: %+v %v waited %v", i, rej, err, waited)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			releases <- release
		}()
		waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.keys[1].waiters) == i })
	}
	// 两个在排队，第三个排不上。
	if _, _, rej, _ := l.admit(context.Background(), 1, lim, 2, time.Second); rej == nil || rej.kind != KindKeyConcurrency {
		t.Fatalf("queue full: %+v", rej)
	}
	hold()
	(<-releases)()
	(<-releases)()
	wg.Wait()
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("order: %v", order)
	}

	// 超时
	hold, _, _, _ = l.admit(context.Background(), 1, lim, 2, time.Second)
	_, waited, rej, _ := l.admit(context.Background(), 1, lim, 2, 50*time.Millisecond)
	if rej == nil || rej.kind != KindKeyConcurrency || waited < 50*time.Millisecond {
		t.Fatalf("timeout: %+v waited %v", rej, waited)
	}
	// 排队时断开
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, _, rej, err := l.admit(ctx, 1, lim, 2, time.Second); rej != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %+v %v", rej, err)
	}
	hold()
	if l.keys[1] != nil {
		t.Fatalf("state kept: %+v", l.keys[1])
	}
}

// 每分钟请求数：满了直接拒绝（不排队），Retry-After 是最早那次放行滑出窗口还要多久；上限调低时要多滑出几个。
func TestKeyLimiterRPM(t *testing.T) {
	l := newKeyLimiter()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	lim := KeyLimits{RPM: 2}
	for range 2 {
		release, _, rej, _ := l.admit(context.Background(), 1, lim, 10, time.Second)
		if rej != nil {
			t.Fatalf("under limit: %+v", rej)
		}
		release()
		now = now.Add(10 * time.Second)
	}
	// 放行时间 1000、1010，现在 1020：1000 那次 40 秒后滑出。
	_, _, rej, _ := l.admit(context.Background(), 1, lim, 10, time.Second)
	if rej == nil || rej.kind != KindKeyRate || rej.err.RetryAfter != 40*time.Second {
		t.Fatalf("rate limited: %+v", rej)
	}
	// 上限调到 1：要等 1010 那次滑出，50 秒。
	_, _, rej, _ = l.admit(context.Background(), 1, KeyLimits{RPM: 1}, 10, time.Second)
	if rej == nil || rej.err.RetryAfter != 50*time.Second {
		t.Fatalf("lowered limit: %+v", rej)
	}
	now = now.Add(40 * time.Second)
	if _, _, rej, _ := l.admit(context.Background(), 1, lim, 10, time.Second); rej != nil {
		t.Fatalf("after window: %+v", rej)
	}
	// 不足一秒按一秒。
	now = now.Add(59*time.Second + 500*time.Millisecond)
	_, _, rej, _ = l.admit(context.Background(), 1, KeyLimits{RPM: 1}, 10, time.Second)
	if rej == nil || rej.err.RetryAfter != time.Second {
		t.Fatalf("sub-second: %+v", rej)
	}
}

// 排队拿到名额时每分钟请求数已满：拒绝，名额交给下一个。上限 2：占着的和第一个排队的放行后满了，第二个排队的被拒。
func TestKeyLimiterRPMAfterQueue(t *testing.T) {
	l := newKeyLimiter()
	lim := KeyLimits{Concurrency: 1, RPM: 2}
	hold, _, _, _ := l.admit(context.Background(), 1, lim, 5, time.Second)
	type result struct {
		release func()
		rej     *keyRejection
	}
	results := make(chan result, 2)
	for i := 1; i <= 2; i++ {
		go func() {
			release, _, rej, _ := l.admit(context.Background(), 1, lim, 5, time.Second)
			results <- result{release, rej}
		}()
		waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.keys[1].waiters) == i })
	}
	hold()
	first := <-results
	if first.rej != nil {
		t.Fatalf("first waiter: %+v", first.rej)
	}
	first.release()
	if second := <-results; second.rej == nil || second.rej.kind != KindKeyRate {
		t.Fatalf("second waiter granted over rpm: %+v", second.rej)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if st := l.keys[1]; st == nil || st.running != 0 || len(st.waiters) != 0 || len(st.admitted) != 2 {
		t.Fatalf("state: %+v", st)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

// Key 的执行名额占到 Response.Close：没关时同一个 Key 的下一个请求被拒（429，记一条 key_concurrency，详情里有排队时长），
// 关了之后能再发；生成失败时也归还。
func TestKeyLimitsHeldUntilClose(t *testing.T) {
	e := newEnv(t, "a")
	p := e.relay.Policy()
	p.KeyQueue, p.KeyQueueWait = 1, 50*time.Millisecond
	e.relay.SetPolicy(p)
	req := Request{Body: reqBody(standard), Model: standard, APIKeyID: 7, KeyLimits: KeyLimits{Concurrency: 1}}

	resp, err := e.relay.Generate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx := logx.WithRequestID(context.Background(), "rid-key-busy")
	_, err = e.relay.Generate(ctx, req)
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusTooManyRequests {
		t.Fatalf("second request: %v", err)
	}
	// 别的 Key 不受影响。
	other := req
	other.APIKeyID = 8
	resp2, err := e.relay.Generate(context.Background(), other)
	if err != nil {
		t.Fatalf("other key: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Close()

	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	// 失败也归还：上游 400 之后还能再发。
	e.up.Script("a", mockupstream.BadRequest)
	if _, err := e.relay.Generate(context.Background(), req); err == nil {
		t.Fatal("scripted 400 should fail")
	}
	resp, err = e.relay.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("after failure: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()

	rec, d := e.usageByRequest("rid-key-busy")
	if rec.StatusCode != http.StatusTooManyRequests || rec.APIKeyID != 7 || d.Error == nil || d.Error.Kind != KindKeyConcurrency ||
		d.Timings == nil || d.Timings.KeyWaitMs == nil || *d.Timings.KeyWaitMs < 50 {
		t.Fatalf("record: %+v detail %+v timings %+v", rec, d.Error, d.Timings)
	}
}
