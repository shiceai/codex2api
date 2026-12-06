package kiro

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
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
func TestGenerateNotSent(t *testing.T) {
	req := toolRequest(t, false)
	generate := func(base, proxy string) error {
		t.Helper()
		resp, err := NewClient(Options{RuntimeBase: base}).Generate(context.Background(), proxy, Credential{APIKey: "k"}, req, false)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("经 %q 请求 %s 应失败", proxy, base)
		}
		return err
	}

	if err := generate("http://"+closedAddr(t), ""); !IsNotSent(err) || IsProxyError(err) {
		t.Fatalf("连不上上游应算没发出去、不是代理故障：%v", err)
	}
	if err := generate("https://"+dropConns(t), ""); !IsNotSent(err) || IsProxyError(err) {
		t.Fatalf("TLS 握手失败应算没发出去、不是代理故障：%v", err)
	}
	if err := generate("https://example.invalid", "http://"+closedAddr(t)); !IsNotSent(err) || !IsProxyError(err) {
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
	if err := generate(srv.URL, ""); IsNotSent(err) {
		t.Fatalf("请求发出去之后断开不应算没发出去：%v", err)
	}
}
