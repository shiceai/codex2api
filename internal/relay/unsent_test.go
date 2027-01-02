package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// splitAdapter 的生成请求发到另一个地址（data），控制面仍是模拟上游。
type splitAdapter struct {
	*mockupstream.Adapter
	data *mockupstream.Adapter
}

func (s splitAdapter) Send(ctx context.Context, hc *http.Client, a upstream.Account, token string, req *upstream.Request) (*upstream.Call, error) {
	return s.data.Send(ctx, hc, a, token, req)
}

// useRuntime 换一个数据面地址重建 relay（控制面仍是模拟上游，调度设置照旧），模拟连不上上游或上游中途断开。
func (e *env) useRuntime(base string) {
	e.t.Helper()
	p := e.relay.Policy()
	if err := e.relay.Close(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	up := splitAdapter{Adapter: &mockupstream.Adapter{Base: e.base}, data: &mockupstream.Adapter{Base: base}}
	e.relay = New(up, outbound.NewRoutes(), e.store, e.enc)
	e.relay.SetPolicy(p)
	if err := e.relay.Reload(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// dropConns 起一个接上连接就断开的监听，返回地址：TCP 能连上，TLS 握手失败。
func dropConns(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return l.Addr().String()
}

// 到上游的 TLS 握手一直失败（线上见过经代理的 TLS handshake timeout）：请求没发到上游，号池只有一个账号也等一下
// 再试一次，仍失败才回 503；不是代理故障，不暂停账号，用量记连不上上游。
func TestUnsentRetriedOnSameAccount(t *testing.T) {
	e := newEnv(t, "a")
	e.useRuntime("https://" + dropConns(t))
	ctx := logx.WithRequestID(context.Background(), "r-unsent")
	start := time.Now()
	_, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard})
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusServiceUnavailable {
		t.Fatalf("应回 503，实际 %v", err)
	}
	if took := time.Since(start); took < unsentRetryDelay {
		t.Fatalf("重试前应等 %s，实际 %s 就返回了", unsentRetryDelay, took)
	}
	if paused := e.relay.Paused(); len(paused) != 0 {
		t.Fatalf("不是代理故障，不应暂停账号：%v", paused)
	}
	rec, d := e.usageByRequest("r-unsent")
	if rec.StatusCode != http.StatusServiceUnavailable || d.Error == nil || d.Error.Kind != KindTransport || len(d.Attempts) != 2 {
		t.Fatalf("用量应记 503 连不上上游、两次尝试：status %d error %+v attempts %+v", rec.StatusCode, d.Error, d.Attempts)
	}
	for _, a := range d.Attempts {
		if a.Result != KindTransport || a.AccountID != e.ids["a"] {
			t.Fatalf("两次尝试都应是账号 a 连不上上游：%+v", d.Attempts)
		}
	}
}

// 没发到上游的重试次数按设置，都在同一账号上，不算在"最多尝试"里：只许尝试一次（不换号）时照样重试，用完也不换号；
// 许换号时重试完再换号。
func TestConnectRetries(t *testing.T) {
	for _, c := range []struct {
		name              string
		retries, attempts int
		want              []string
	}{
		{"不重试", 0, 1, []string{"a"}},
		{"不换号时照样重试", 1, 1, []string{"a", "a"}},
		{"重试两次", 2, 1, []string{"a", "a", "a"}},
		{"重试完再换号", 1, 2, []string{"a", "a", "b", "b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, "a", "b")
			e.useRuntime("https://" + dropConns(t))
			p := e.relay.Policy()
			p.ConnectRetries, p.MaxAttempts = c.retries, c.attempts
			e.relay.SetPolicy(p)
			ctx := logx.WithRequestID(context.Background(), "r-retries")
			if _, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard}); err == nil {
				t.Fatal("一直连不上应失败")
			}
			_, d := e.usageByRequest("r-retries")
			names := map[int64]string{e.ids["a"]: "a", e.ids["b"]: "b"}
			var got []string
			for _, a := range d.Attempts {
				got = append(got, names[a.AccountID])
			}
			// 先选到哪个账号由轮询定，只看换号的位置。
			if len(got) > 0 && got[0] == "b" {
				for i, k := range got {
					got[i] = map[string]string{"a": "b", "b": "a"}[k]
				}
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("尝试的账号应是 %v，实际 %v", c.want, got)
			}
			// 名额都还了：还能照并发上限选到账号。
			for _, id := range e.ids {
				if n := e.relay.pool.InFlight(id); n != 0 {
					t.Fatalf("账号 %d 还占着 %d 个并发名额", id, n)
				}
			}
		})
	}
}

// 等着重试时客户端断开：不再重试，按取消记，并发名额归还。
func TestConnectRetryCanceled(t *testing.T) {
	e := newEnv(t, "a")
	e.useRuntime("https://" + dropConns(t))
	ctx, cancel := context.WithTimeout(logx.WithRequestID(context.Background(), "r-cancel"), unsentRetryDelay/2)
	defer cancel()
	if _, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard}); err == nil {
		t.Fatal("客户端断开应失败")
	}
	rec, d := e.usageByRequest("r-cancel")
	if rec.StatusCode != StatusClientClosed || len(d.Attempts) != 1 {
		t.Fatalf("应按取消记、只尝试一次：status %d attempts %+v", rec.StatusCode, d.Attempts)
	}
	if n := e.relay.pool.InFlight(e.ids["a"]); n != 0 {
		t.Fatalf("还占着 %d 个并发名额", n)
	}
}

// 请求发到上游之后连接断开：上游可能已经开始生成、扣了额度，不在同一账号重试，只换号；只有一个账号时直接回 503。
func TestSentFailureNotRetriedOnSameAccount(t *testing.T) {
	e := newEnv(t, "a")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}))
	defer srv.Close()
	e.useRuntime(srv.URL)
	ctx := logx.WithRequestID(context.Background(), "r-sent")
	_, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard})
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusServiceUnavailable {
		t.Fatalf("应回 503，实际 %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("请求已经发到上游，不应在同一账号重发：上游收到 %d 次", n)
	}
	rec, d := e.usageByRequest("r-sent")
	if rec.StatusCode != http.StatusServiceUnavailable || len(d.Attempts) != 1 || d.Attempts[0].Result != KindTransport {
		t.Fatalf("用量应记 503、一次连不上上游的尝试：status %d attempts %+v", rec.StatusCode, d.Attempts)
	}
}
