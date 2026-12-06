package relay

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

func TestDecide(t *testing.T) {
	now := time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)
	p := DefaultPolicy()
	cases := []struct {
		name string
		err  upstream.Failure
		want decision
	}{
		{"账号被封：停用，不换号", upstream.Failure{Kind: upstream.KindTOSViolation},
			decision{action: actionReturn, disable: ReasonSuspended}},
		{"凭据失效：停用，换号", upstream.Failure{Kind: upstream.KindUnauthorized},
			decision{action: actionRetry, disable: ReasonUnauthorized}},
		{"适配建议换号：换号，不冷却", upstream.Failure{Kind: "x_unsupported", Advice: &upstream.Advice{Retry: true}},
			decision{action: actionRetry}},
		{"适配建议冷却并停用：照做，不换号", upstream.Failure{Kind: upstream.KindServerError, Advice: &upstream.Advice{Cooldown: time.Hour, Disable: "x"}},
			decision{action: actionReturn, cooldown: time.Hour, disable: "x"}},
		{"原因不明的 403：不动账号，不换号", upstream.Failure{Kind: upstream.KindForbidden},
			decision{action: actionReturn}},
		{"额度耗尽带恢复时间：冷却到恢复，换号", upstream.Failure{Kind: upstream.KindQuotaExhausted, ResetAt: now.Add(6 * time.Hour)},
			decision{action: actionRetry, cooldown: 6 * time.Hour}},
		{"恢复时间离谱：封顶", upstream.Failure{Kind: upstream.KindQuotaExhausted, ResetAt: now.Add(90 * 24 * time.Hour)},
			decision{action: actionRetry, cooldown: maxResetCooldown}},
		{"额度耗尽不带时间：先冷却 quotaCooldown", upstream.Failure{Kind: upstream.KindQuotaExhausted},
			decision{action: actionRetry, cooldown: quotaCooldown}},
		{"恢复时间不足 1 秒：按 1 秒", upstream.Failure{Kind: upstream.KindRateLimit, ResetAt: now.Add(100 * time.Millisecond)},
			decision{action: actionRetry, cooldown: time.Second}},
		{"限流不带时间：连续退避，换号", upstream.Failure{Kind: upstream.KindRateLimit},
			decision{action: actionRetry, backoff: true}},
		{"容量不足：短暂退避，换号", upstream.Failure{Kind: upstream.KindModelCapacity},
			decision{action: actionRetry, cooldown: capacityCooldown}},
		{"5xx：休息，换号", upstream.Failure{Kind: upstream.KindServerError},
			decision{action: actionRetry, cooldown: p.ServerErrorCooldown}},
		{"请求本身的错误：原样返回", upstream.Failure{Kind: upstream.KindClientError},
			decision{action: actionReturn}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decide(tc.err, p, now); got != tc.want {
				t.Fatalf("期望 %+v，实际 %+v", tc.want, got)
			}
		})
	}

	// 5xx 休息时间设成 0：不冷却。
	p.ServerErrorCooldown = 0
	if got := decide(upstream.Failure{Kind: upstream.KindServerError}, p, now); got.cooldown != 0 || got.action != actionRetry {
		t.Fatalf("5xx 休息为 0 时不应冷却：%+v", got)
	}
}

func TestRateLimitBackoff(t *testing.T) {
	p := DefaultPolicy() // 60 秒起，最多 300 秒
	want := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 300 * time.Second, 300 * time.Second}
	for i, w := range want {
		if got := rateLimitBackoff(i+1, p); got != w {
			t.Fatalf("连续第 %d 次应冷却 %v，实际 %v", i+1, w, got)
		}
	}
}

func TestErrFromUpstream(t *testing.T) {
	cases := []struct {
		name         string
		err          upstream.Failure
		status       int
		code, msgHas string
	}{
		{"403 改写成 503，不带上游说明",
			upstream.Failure{Status: 403, Kind: upstream.KindTOSViolation, Message: "Your account is banned. Terms"},
			503, "UNAVAILABLE", "temporarily unavailable"},
		{"400 保留状态和说明",
			upstream.Failure{Status: 400, Kind: upstream.KindClientError, Message: "Improperly formed request."},
			400, "INVALID_ARGUMENT", "Improperly formed request."},
		{"404 没有说明时补上",
			upstream.Failure{Status: 404, Kind: upstream.KindClientError},
			404, "NOT_FOUND", "Not Found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := errFromUpstream(tc.err)
			if e.Status != tc.status || e.Code != tc.code || !strings.Contains(e.Message, tc.msgHas) {
				t.Fatalf("期望 %d %s %q，实际 %+v", tc.status, tc.code, tc.msgHas, e)
			}
			if tc.status == 503 && strings.Contains(e.Message, "Terms") {
				t.Fatalf("不应暴露上游说明：%q", e.Message)
			}
		})
	}
}

func TestExhaustedError(t *testing.T) {
	rateLimited := &failure{kind: upstream.KindRateLimit, err: errors.New("429"), cooldown: 90 * time.Second}
	serverError := &failure{kind: upstream.KindServerError, err: errors.New("500")}
	unreachable := &failure{err: errors.New("proxyconnect tcp: connection refused")}
	cases := []struct {
		name       string
		poolErr    error
		last       *failure
		status     int
		retryAfter time.Duration // 0 表示不带
	}{
		{"都在冷却：429，按最早恢复", &pool.UnavailableError{RetryAt: time.Now().Add(42 * time.Second)}, nil, 429, 42 * time.Second},
		{"并发都满：429，1 秒后重试", &pool.UnavailableError{Busy: true}, nil, 429, time.Second},
		{"都试过且最后是限流：429，按施加的冷却", &pool.UnavailableError{}, rateLimited, 429, 90 * time.Second},
		{"尝试次数用完且最后是 5xx：503", nil, serverError, 503, 0},
		{"最后是连不上：503，号池的恢复时间不当限流", &pool.UnavailableError{RetryAt: time.Now().Add(time.Minute)}, unreachable, 503, 0},
		{"没有任何账号：503", pool.ErrNoAccount, nil, 503, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := exhaustedError(tc.poolErr, tc.last, 90*time.Second)
			if e.Status != tc.status {
				t.Fatalf("状态应为 %d，实际 %d", tc.status, e.Status)
			}
			if tc.retryAfter == 0 && e.RetryAfter != 0 {
				t.Fatalf("不应带 Retry-After，实际 %v", e.RetryAfter)
			}
			if tc.retryAfter != 0 && (e.RetryAfter < tc.retryAfter-time.Second || e.RetryAfter > tc.retryAfter+time.Second) {
				t.Fatalf("Retry-After 应约为 %v，实际 %v", tc.retryAfter, e.RetryAfter)
			}
			if e.Status == http.StatusTooManyRequests && e.Code != "RESOURCE_EXHAUSTED" {
				t.Fatalf("429 的 code 应为 RESOURCE_EXHAUSTED：%s", e.Code)
			}
		})
	}
	if d := retryAfter(1500 * time.Millisecond); d != 2*time.Second {
		t.Fatalf("Retry-After 应向上取整到秒：%v", d)
	}
}
