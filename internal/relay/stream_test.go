package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 流式中途上游不再发数据：超过空闲超时就断开，读响应体得到 ErrStreamIdle，已收到的内容保留；
// 用量记成失败（504，原因 stream_idle）。
func TestStreamIdleTimeout(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1")
	p := e.relay.Policy()
	p.StreamIdleTimeout = 200 * time.Millisecond
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.StallStream)

	start := time.Now()
	resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-idle"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Close()
	elapsed := time.Since(start)
	if !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("want ErrStreamIdle, got %v", err)
	}
	if !strings.Contains(string(got), "from a (") {
		t.Fatalf("frame before stall lost: %q", got)
	}
	if elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("idle cut after %s", elapsed)
	}

	rec, d := e.usageByRequest("r-idle")
	if rec.StatusCode != http.StatusGatewayTimeout || d.Error == nil || d.Error.Kind != KindStreamIdle ||
		len(d.Attempts) != 1 || d.Attempts[0].Result != KindStreamIdle {
		t.Fatalf("usage: status %d detail %+v", rec.StatusCode, d)
	}
	// 最长间隔是最后一帧到断开：不短于空闲超时。
	if d.Timings == nil || d.Timings.MaxGapMs == nil || *d.Timings.MaxGapMs < 200 {
		t.Fatalf("max gap: %+v", d.Timings)
	}
}

// 请求用开始时的配置快照：中途改了空闲超时，正在进行的流仍按原来的时长断开，用量里记的也是原来的时长。
func TestStreamUsesConfigSnapshot(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1")
	p := e.relay.Policy()
	p.StreamIdleTimeout = 200 * time.Millisecond
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.StallStream)

	resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-snapshot"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	p.StreamIdleTimeout = 10 * time.Minute
	e.relay.SetPolicy(p)
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("进行中的流应按原来的 200ms 断开，实际 %v", err)
	}
	resp.Close()

	_, d := e.usageByRequest("r-snapshot")
	if d.Error == nil || !strings.Contains(d.Error.Message, "200ms") {
		t.Fatalf("用量里应记实际用的 200ms：%+v", d.Error)
	}
}

// 空闲超时关闭（0）时不检查，正常的流不受影响。
func TestStreamIdleDisabled(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1")
	p := e.relay.Policy()
	p.StreamIdleTimeout = 0
	e.relay.SetPolicy(p)
	status, body, _, err := e.generate("m1", true)
	if err != nil || status != http.StatusOK || !strings.Contains(body, "from a (") {
		t.Fatalf("stream: %d %q %v", status, body, err)
	}
}

// 上游在流式中途推来限流错误事件：之前的内容照常给客户端，错误事件不转发，读响应体得到它，改写成 429 错误事件；
// 账号和非 2xx 一样冷却（限流从 RateLimitBase 起），用量记成失败（429、rate_limit），下一个请求换号。
func TestMidStreamErrorFrame(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.up.Script("a", mockupstream.MidStreamError)
	resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-mid"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if served := e.account(resp.call.lease.Account.ID); served != "a" {
		t.Fatalf("应由 a 开始输出，实际 %s", served)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Close()
	if !strings.Contains(string(got), "from a (") || strings.Contains(string(got), "Too many requests") {
		t.Fatalf("错误帧之前的内容应照常输出、错误帧不转发：%q", got)
	}
	if re := StreamFailure(err); re == nil || re.Status != http.StatusTooManyRequests || re.Code != "RESOURCE_EXHAUSTED" {
		t.Fatalf("错误帧应改写成 429 错误事件，实际 %v → %+v", err, re)
	}
	cds := e.relay.Cooldowns()[e.ids["a"]]
	if len(cds) != 1 || cds[0].Model != "m1" || time.Until(cds[0].Until) < 50*time.Second {
		t.Fatalf("a 的 m1 应冷却约 60 秒，实际 %+v", cds)
	}
	if _, _, rt, err := e.generate("m1", true); err != nil || rt != "b" {
		t.Fatalf("a 冷却中，下一个请求应换到 b，实际 %s %v", rt, err)
	}

	rec, d := e.usageByRequest("r-mid")
	if rec.StatusCode != http.StatusTooManyRequests || d.Error == nil || d.Error.Kind != "rate_limit" ||
		len(d.Attempts) != 1 || d.Attempts[0].Status != http.StatusTooManyRequests || d.Attempts[0].CooldownMs < 50_000 {
		t.Fatalf("用量应记成 429 失败并带冷却：status %d detail %+v", rec.StatusCode, d)
	}
}

// 上游在流式中途断开连接：之前的内容照常给客户端，读响应体得到连接错误，改写成 502 错误事件；
// 用量记成失败（502、transport），账号不冷却。
func TestMidStreamUpstreamDrop(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", mockupstream.DropMidStream)
	resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-drop"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Close()
	if !strings.Contains(string(got), "from a (") {
		t.Fatalf("断开之前的内容应照常输出：%q", got)
	}
	if re := StreamFailure(err); re == nil || re.Status != http.StatusBadGateway || re.Code != "UNAVAILABLE" {
		t.Fatalf("上游断开应改写成 502 错误事件，实际 %v → %+v", err, re)
	}
	if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("连接断开不冷却账号：%+v", cds)
	}

	rec, d := e.usageByRequest("r-drop")
	if rec.StatusCode != http.StatusBadGateway || d.Error == nil || d.Error.Kind != KindTransport ||
		!strings.Contains(d.Error.Message, "mid-stream") || len(d.Attempts) != 1 || d.Attempts[0].Result != KindTransport {
		t.Fatalf("用量应记成 502 失败：status %d detail %+v", rec.StatusCode, d)
	}
}

// 客户端在输出中途断开：请求的 ctx 取消后读上游失败，或者转发失败、没读完就关闭，用量都记成客户端取消（499），
// 不记成成功；上游这时不报用量，token 为空。
func TestMidStreamClientLeft(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", mockupstream.StallStream, mockupstream.StallStream)

	ctx, cancel := context.WithCancel(logx.WithRequestID(context.Background(), "r-cancel"))
	defer cancel()
	resp, err := e.relay.Generate(ctx, Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64<<10)
	var got []byte
	for !strings.Contains(string(got), "from a (") {
		n, err := resp.Body.Read(buf)
		if err != nil {
			t.Fatalf("应先收到第一段内容：%q %v", got, err)
		}
		got = append(got, buf[:n]...)
	}
	cancel()
	_, err = io.ReadAll(resp.Body)
	resp.Close()
	if err == nil || StreamFailure(err) != nil {
		t.Fatalf("客户端断开后读取应失败且不发错误事件：%v", err)
	}

	resp, err = e.relay.Generate(logx.WithRequestID(context.Background(), "r-left"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatal(err)
	}
	resp.Close()

	for _, id := range []string{"r-cancel", "r-left"} {
		rec, d := e.usageByRequest(id)
		if rec.StatusCode != StatusClientClosed || rec.OutputTokens != 0 || d.Error == nil || d.Error.Kind != KindCanceled ||
			!strings.Contains(d.Error.Message, "输出中途断开") || len(d.Attempts) != 1 || d.Attempts[0].Result != KindCanceled {
			t.Fatalf("%s：用量应记成客户端取消：status %d detail %+v", id, rec.StatusCode, d)
		}
	}
}

// 流式中途出错时给客户端的错误事件：空闲断开 504，错误帧按分类改写，上游连接断开 502；正常结束和客户端断开不发。
func TestStreamFailure(t *testing.T) {
	cases := []struct {
		err    error
		status int
	}{
		{ErrStreamIdle, http.StatusGatewayTimeout},
		{&upstream.StreamError{Failure: upstream.Failure{Status: 429, Kind: upstream.KindRateLimit}}, http.StatusTooManyRequests},
		{&upstream.StreamError{Failure: upstream.Failure{Status: 500, Kind: upstream.KindServerError, Message: "internal detail"}}, http.StatusServiceUnavailable},
		{&upstream.StreamError{Failure: upstream.Failure{Status: 400, Kind: upstream.KindClientError, Message: "bad part"}}, http.StatusBadRequest},
		{io.ErrUnexpectedEOF, http.StatusBadGateway},
		{io.EOF, 0},
		{context.Canceled, 0},
	}
	for _, tc := range cases {
		re := StreamFailure(tc.err)
		if (re == nil) != (tc.status == 0) || (re != nil && re.Status != tc.status) {
			t.Fatalf("%v → %+v，期望 %d", tc.err, re, tc.status)
		}
		if re != nil && tc.status >= 500 && strings.Contains(re.Message, "internal detail") {
			t.Fatalf("5xx 不应把上游原文发给客户端：%s", re.Message)
		}
	}
}

// 流式在第一帧发给客户端之前出错（错误帧、连接断开、空闲超时）：客户端什么都还没收到，换号重试，
// 拿到的是 b 的完整结果；用量记成功，详情里第一次尝试记失败原因，错误帧和非 2xx 一样冷却。
func TestStreamRetriesBeforeFirstFrame(t *testing.T) {
	cases := []struct {
		name     string
		script   int
		result   string
		cooldown bool
	}{
		{"错误帧", mockupstream.FirstFrameError, string(upstream.KindRateLimit), true},
		{"连接断开", mockupstream.DropBeforeFrame, KindTransport, false},
		{"空闲超时", mockupstream.StallBeforeFrame, KindStreamIdle, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "a", "b")
			p := e.relay.Policy()
			p.StreamIdleTimeout = 200 * time.Millisecond
			p.RateLimitRetryDelay = 0
			e.relay.SetPolicy(p)
			e.up.Script("a", tc.script)

			resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-first"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Close()
			if served := e.account(resp.call.lease.Account.ID); err != nil || served != "b" || !strings.Contains(string(got), "from b (") || strings.Contains(string(got), "error") {
				t.Fatalf("应透明地换到 b 并拿到完整结果，实际 %s %v %q", served, err, got)
			}
			if cds := e.relay.Cooldowns()[e.ids["a"]]; (len(cds) > 0) != tc.cooldown {
				t.Fatalf("a 的冷却不对（期望 %v）：%+v", tc.cooldown, cds)
			}
			rec, d := e.usageByRequest("r-first")
			if rec.StatusCode != http.StatusOK || len(d.Attempts) != 2 || d.Attempts[0].Result != tc.result || d.Attempts[1].Result != "success" {
				t.Fatalf("用量应记成功、第一次尝试记 %s：status %d attempts %+v", tc.result, rec.StatusCode, d.Attempts)
			}
		})
	}
}

// 只有一个账号、上游回了 200，交给客户端之前就断开或流不完整：没有别的账号，客户端收到 503；用量记最终状态，
// 详情另记上游的连接方式、时间点、请求 ID 和请求摘要，排查断在哪一步。
func TestLostBeforeFirstFrameRecordsUpstream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script int
		stream bool
	}{
		{"非流式流不完整", mockupstream.Incomplete, false},
		{"流式连接断开", mockupstream.DropBeforeFrame, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "a")
			e.up.Script("a", tc.script)
			_, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-lost"), Request{Body: reqBody("m1"), Model: "m1", Stream: tc.stream})
			if re := relayError(t, err); re.Status != http.StatusServiceUnavailable {
				t.Fatalf("应返回 503，实际 %d %v", re.Status, err)
			}
			rec, d := e.usageByRequest("r-lost")
			if rec.StatusCode != http.StatusServiceUnavailable || d.Error == nil || d.Error.Kind != KindTransport ||
				len(d.Attempts) != 1 || d.Attempts[0].Status != http.StatusOK {
				t.Fatalf("用量应记 503 transport：status %d detail %+v", rec.StatusCode, d)
			}
			if d.Transport == nil || d.Transport.Client != "http" || d.Transport.Upstream != "HTTP/1.1" || d.ResponseID == "" ||
				d.Timings == nil || d.Timings.HeaderMs == nil || d.Timings.SentMs == nil || d.Timings.AcquireMs == nil ||
				d.Request == nil || d.Request.Bytes == 0 {
				t.Fatalf("详情应记上游的连接方式、时间点、请求 ID 和请求摘要：transport %+v timings %+v id %q request %+v",
					d.Transport, d.Timings, d.ResponseID, d.Request)
			}
		})
	}
}

// 只有一个账号、第一帧就是限流异常帧：没有别的账号，客户端直接收到错误（429），而不是 200 加错误事件；
// 用量记异常帧的状态码（上游 HTTP 状态是 200）。
func TestStreamErrorFrameFirstExhausted(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", mockupstream.FirstFrameError)
	_, err := e.relay.Generate(logx.WithRequestID(context.Background(), "r-only"), Request{Body: reqBody("m1"), Model: "m1", Stream: true})
	if re := relayError(t, err); re.Status != http.StatusTooManyRequests {
		t.Fatalf("应直接返回 429，实际 %d %v", re.Status, err)
	}
	rec, d := e.usageByRequest("r-only")
	if rec.StatusCode != http.StatusTooManyRequests || d.Error == nil || d.Error.Kind != string(upstream.KindRateLimit) {
		t.Fatalf("用量应记 429 rate_limit：status %d detail %+v", rec.StatusCode, d)
	}
}
