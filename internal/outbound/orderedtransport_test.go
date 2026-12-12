package outbound

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestOrderHeaders(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/models?client_version=1", nil)
	req.Header.Set("Authorization", "Bearer x")
	req.Header.Set("Version", "1")
	req.Header.Set("X-Extra-B", "b")
	req.Header.Set("X-Extra-A", "a")
	req.Header.Set("Accept", "*/*")
	got := orderHeaders(req, []string{"version", "authorization", "missing", "accept", "host"})
	want := []Header{{"version", "1"}, {"authorization", "Bearer x"}, {"accept", "*/*"}, {"host", "chatgpt.com"},
		{"x-extra-a", "a"}, {"x-extra-b", "b"}}
	if !equalHeaders(got, want) {
		t.Fatalf("顺序不对：%v", got)
	}
	// 名字原样大小写；没列 host 时放最后。
	got = orderHeaders(req, []string{"Accept", "Version"})
	if got[0].Name != "Accept" || got[1].Name != "Version" || got[len(got)-1] != (Header{"host", "chatgpt.com"}) {
		t.Fatalf("大小写或 host 位置不对：%v", got)
	}
}

func equalHeaders(a, b []Header) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// roundTripOrdered 写出的请求逐字节照给定的顺序，不多加头；gzip 响应解压后交出，去掉 Content-Encoding。
func TestRoundTripOrderedRaw(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		var head strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			head.WriteString(line)
			if line == "\r\n" {
				break
			}
		}
		got <- head.String()
		var gz bytes.Buffer
		w := gzip.NewWriter(&gz)
		_, _ = w.Write([]byte(`{"ok":true}`))
		_ = w.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Length: "+strconv.Itoa(gz.Len())+"\r\n\r\n")
		_, _ = c.Write(gz.Bytes())
	}()

	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/models?client_version=1", nil)
	req.Header.Set("Authorization", "Bearer x")
	req.Header.Set("Accept-Encoding", "zstd,gzip")
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := roundTripOrdered(context.Background(), conn, req, orderHeaders(req, []string{"authorization", "accept-encoding", "host"}))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"ok":true}` || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("响应应已解压：%q %v", body, resp.Header)
	}
	wantHead := "GET /backend-api/codex/models?client_version=1 HTTP/1.1\r\nauthorization: Bearer x\r\n" +
		"accept-encoding: zstd,gzip\r\nhost: chatgpt.com\r\n\r\n"
	if h := <-got; h != wantHead {
		t.Fatalf("写出的请求不对：\n%q\n应为\n%q", h, wantHead)
	}
}

// WebSocket 库经 *http.Client 握手时，带了 WithHeaderOrder 的升级请求由 orderedTransport 自己写，101 后连接交给库，
// 能正常收发；服务器先发的数据（和 101 一起到、被读响应头时缓冲的）不丢。
func TestOrderedTransportWebSocket(t *testing.T) {
	seen := make(chan http.Header, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte("hello"))
		typ, msg, err := c.Read(ctx)
		if err != nil {
			return
		}
		_ = c.Write(ctx, typ, append([]byte("echo:"), msg...))
	}))
	defer srv.Close()

	fp := mustHello(t)
	tr := &orderedTransport{base: http.DefaultTransport.(*http.Transport).Clone(),
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return dialTLSVerify(ctx, raw, host, fp)
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	order := []string{"Host", "Connection", "Upgrade", "Sec-WebSocket-Version", "Sec-WebSocket-Key", "authorization"}
	c, _, err := websocket.Dial(WithHeaderOrder(ctx, order), srv.URL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr}, HTTPHeader: http.Header{"Authorization": {"Bearer x"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if h := <-seen; h.Get("Authorization") != "Bearer x" || h.Get("Sec-Websocket-Key") == "" || h.Get("User-Agent") != "" {
		t.Fatalf("握手头不对（不应自动加 User-Agent）：%v", h)
	}
	if _, msg, err := c.Read(ctx); err != nil || string(msg) != "hello" {
		t.Fatalf("服务器先发的消息：%q %v", msg, err)
	}
	if err := c.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := c.Read(ctx); err != nil || string(msg) != "echo:ping" {
		t.Fatalf("回显：%q %v", msg, err)
	}
}

// 没标顺序、或不是 https 时照旧交给 net/http（它会补 User-Agent）。
func TestOrderedTransportFallback(t *testing.T) {
	ua := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ua <- r.Header.Get("User-Agent") }))
	defer srv.Close()
	tr := &orderedTransport{base: http.DefaultTransport.(*http.Transport).Clone(),
		dial: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("不该自己拨号")
			return nil, nil
		}}
	hc := &http.Client{Transport: tr}
	for _, ctx := range []context.Context{context.Background(), WithHeaderOrder(context.Background(), []string{"host"})} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := <-ua; !strings.HasPrefix(got, "Go-http-client") {
			t.Fatalf("应走 net/http：UA %q", got)
		}
	}
}
