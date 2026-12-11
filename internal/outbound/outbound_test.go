package outbound

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// closedAddr 返回一个没人监听的本机地址：连上去立即被拒。
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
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

// 请求没发到上游（连不上上游或代理、TLS 握手失败）时报 NotSentError，原错误（如代理故障）还认得出；
// 请求已经发出去之后断开的不算。
func TestPostNotSent(t *testing.T) {
	routes := NewRoutes()
	post := func(target, proxy string) error {
		t.Helper()
		rt, err := routes.Get(proxy)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := Post(context.Background(), rt.Data, target, []byte("{}"), func(http.Header) {})
		if err == nil {
			resp.Body.Close()
			t.Fatalf("经 %q 请求 %s 应失败", proxy, target)
		}
		return err
	}

	if err := post("http://"+closedAddr(t), ""); !IsNotSent(err) || IsProxyError(err) {
		t.Fatalf("连不上上游应算没发出去、不是代理故障：%v", err)
	}
	if err := post("https://"+dropConns(t), ""); !IsNotSent(err) || IsProxyError(err) {
		t.Fatalf("TLS 握手失败应算没发出去、不是代理故障：%v", err)
	}
	if err := post("https://example.invalid", "http://"+closedAddr(t)); !IsNotSent(err) || !IsProxyError(err) {
		t.Fatalf("连不上代理应算没发出去，也认得出是代理故障：%v", err)
	}

	// 上游读完请求后不回应就断开：请求已经到了上游，不算没发出去。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}))
	defer srv.Close()
	if err := post(srv.URL, ""); IsNotSent(err) {
		t.Fatalf("请求发出去之后断开不应算没发出去：%v", err)
	}
}

// 代理地址不合法时 Get 报代理故障；Forget 之后同一地址重新创建客户端。
func TestRoutes(t *testing.T) {
	routes := NewRoutes()
	if _, err := routes.Get("ftp://h:1"); !IsProxyError(err) {
		t.Fatalf("不支持的协议应报代理故障：%v", err)
	}
	a, err := routes.Get("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := routes.Get("http://127.0.0.1:1"); b != a {
		t.Fatal("同一代理应复用客户端")
	}
	routes.Forget("http://127.0.0.1:1")
	if b, _ := routes.Get("http://127.0.0.1:1"); b == a {
		t.Fatal("Forget 之后应重新创建")
	}
}

// 发到同一个 HTTP/2 服务的两次请求：第一次新建连接，第二次复用；都记下请求发完的时间。
func TestPostConn(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	hc := srv.Client()
	for i, want := range []bool{false, true} {
		before := time.Now()
		resp, conn, err := PostConn(context.Background(), hc, srv.URL, []byte(`{}`), func(http.Header) {})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("应走 HTTP/2：%s", resp.Proto)
		}
		if conn.Reused != want || conn.Wait < 0 || conn.SentAt.Before(before) || conn.SentAt.After(time.Now()) {
			t.Fatalf("第 %d 次：复用应为 %v，%+v", i+1, want, conn)
		}
	}
}
