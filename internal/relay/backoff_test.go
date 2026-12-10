package relay

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 适配建议同号退避重试：在同一账号上重试成功，不换号、不冷却；同号重试不算在最多尝试次数里，尝试按顺序编号。
func TestSameAccountBackoff(t *testing.T) {
	e := newEnv(t, "a", "b")
	p := e.relay.Policy()
	p.MaxAttempts = 1
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.Busy, mockupstream.Busy)
	resp, err := e.relay.Generate(context.Background(), Request{Body: reqBody(standard), Model: standard})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	if got := e.account(resp.call.lease.Account.ID); got != "a" || e.gen("a") != 3 || e.gen("b") != 0 {
		t.Fatalf("应在 a 上重试两次后成功：served by %s，a %d 次，b %d 次", got, e.gen("a"), e.gen("b"))
	}
	if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("同号重试不冷却：%+v", cds)
	}
	var tries []int
	var results []string
	for _, a := range resp.trace.attempts {
		tries, results = append(tries, a.Try), append(results, a.Result)
	}
	if len(tries) != 3 || tries[0] != 1 || tries[1] != 2 || tries[2] != 3 || results[0] != string(upstream.KindServerError) ||
		results[2] != "success" {
		t.Fatalf("尝试记录：%v %v", tries, results)
	}
	if n := e.relay.pool.InFlight(e.ids["a"]); n != 0 {
		t.Fatalf("名额应归还，实际占用 %d", n)
	}
}

// 同号重试用完：建议换号的换到别的账号（不冷却），建议返回的把错误返回给客户端、不换号。
func TestSameAccountBackoffExhausted(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.relay.SetPolicy(func() Policy { p := e.relay.Policy(); p.MaxAttempts = 2; return p }())
	e.up.Script("a", mockupstream.Busy, mockupstream.Busy, mockupstream.Busy)
	if status, _, key, err := e.generate(standard, false); err != nil || status != http.StatusOK || key != "b" {
		t.Fatalf("应换到 b 成功：%d %s %v", status, key, err)
	}
	if e.gen("a") != 3 {
		t.Fatalf("a 应试 3 次（首次加 2 次同号重试），实际 %d", e.gen("a"))
	}
	if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("建议不冷却时不冷却：%+v", cds)
	}

	e = newEnv(t, "a", "b")
	e.up.Script("a", mockupstream.BusyReturn, mockupstream.BusyReturn, mockupstream.BusyReturn)
	_, _, _, err := e.generate(standard, false)
	if re := relayError(t, err); re.Status != http.StatusServiceUnavailable || e.gen("a") != 3 || e.gen("b") != 0 {
		t.Fatalf("应在 a 上试 3 次后返回 503、不换号：%+v，a %d 次，b %d 次", re, e.gen("a"), e.gen("b"))
	}
}

// 上游给了等待时间：不超过上限按它等，超过上限不同号重试、直接换号。
func TestSameAccountBackoffRetryAfter(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.up.Script("a", mockupstream.BusyRetryAfter)
	start := time.Now()
	if status, _, key, err := e.generate(standard, false); err != nil || status != http.StatusOK || key != "a" {
		t.Fatalf("应等 1 秒后在 a 上成功：%d %s %v", status, key, err)
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Fatalf("应按 Retry-After 等 1 秒，实际 %v", d)
	}

	e = newEnv(t, "a", "b")
	e.up.Script("a", mockupstream.BusyLongWait)
	start = time.Now()
	if status, _, key, err := e.generate(standard, false); err != nil || status != http.StatusOK || key != "b" || e.gen("a") != 1 {
		t.Fatalf("等待超过上限时应直接换到 b：%d %s %v，a %d 次", status, key, err, e.gen("a"))
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("不应等待，实际 %v", d)
	}
}

// 等待同号重试时客户端取消：立即结束、归还名额。
func TestSameAccountBackoffCanceled(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", mockupstream.BusyRetryAfter)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard}); err == nil {
		t.Fatal("应失败")
	}
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Fatalf("取消后应立即结束，实际 %v", d)
	}
	if n := e.relay.pool.InFlight(e.ids["a"]); n != 0 {
		t.Fatalf("名额应归还，实际占用 %d", n)
	}
}

func TestSameAccountWait(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := &upstream.Backoff{Max: 4, Base: 500 * time.Millisecond, Cap: 1500 * time.Millisecond, MaxWait: time.Minute}
	for done, want := range []time.Duration{500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 1500 * time.Millisecond} {
		if d, ok := sameAccountWait(b, upstream.Failure{}, done, now); !ok || d != want {
			t.Errorf("第 %d 次：%v %v，应为 %v", done+1, d, ok, want)
		}
	}
	if _, ok := sameAccountWait(b, upstream.Failure{}, 4, now); ok {
		t.Error("用完次数后不应再重试")
	}
	if _, ok := sameAccountWait(nil, upstream.Failure{}, 0, now); ok {
		t.Error("没建议时不应重试")
	}
	if d, ok := sameAccountWait(b, upstream.Failure{ResetAt: now.Add(time.Minute)}, 0, now); !ok || d != time.Minute {
		t.Errorf("等于上限应按它等：%v %v", d, ok)
	}
	if _, ok := sameAccountWait(b, upstream.Failure{ResetAt: now.Add(time.Minute + time.Second)}, 0, now); ok {
		t.Error("超过上限不应同号重试")
	}
	j := &upstream.Backoff{Max: 1, Base: time.Second, Cap: time.Second, JitterMin: 50 * time.Millisecond, JitterMax: 250 * time.Millisecond}
	for range 50 {
		if d, _ := sameAccountWait(j, upstream.Failure{}, 0, now); d < 1050*time.Millisecond || d >= 1250*time.Millisecond {
			t.Fatalf("随机等待超出范围：%v", d)
		}
	}
}

// 建议不换号的 429 返回给客户端时带上上游给的恢复时间。
func TestErrFromUpstreamRateLimit(t *testing.T) {
	f := upstream.NewFailure(http.StatusTooManyRequests, upstream.KindRateLimit, "busy", nil)
	f.ResetAt = time.Now().Add(33500 * time.Millisecond)
	re := errFromUpstream(f)
	if re.Status != http.StatusTooManyRequests || re.Code != "RESOURCE_EXHAUSTED" || re.RetryAfter != 34*time.Second || re.Message != "busy" {
		t.Fatalf("%+v", re)
	}
	if re := errFromUpstream(upstream.NewFailure(http.StatusTooManyRequests, upstream.KindRateLimit, "busy", nil)); re.RetryAfter != 0 {
		t.Fatalf("没给恢复时间时不带 Retry-After：%+v", re)
	}
}
