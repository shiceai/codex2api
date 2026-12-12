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
	got := orderHeaders(req, []string{"version", "authorization", "missing", "accept", "host"}, -1)
	want := []Header{{"version", "1"}, {"authorization", "Bearer x"}, {"accept", "*/*"}, {"host", "chatgpt.com"},
		{"x-extra-a", "a"}, {"x-extra-b", "b"}}
	if !equalHeaders(got, want) {
		t.Fatalf("顺序不对：%v", got)
	}
	// 名字原样大小写；没列 host 时放最后。
	got = orderHeaders(req, []string{"Accept", "Version"}, -1)
	if got[0].Name != "Accept" || got[1].Name != "Version" || got[len(got)-1] != (Header{"host", "chatgpt.com"}) {
		t.Fatalf("大小写或 host 位置不对：%v", got)
	}
	// 有请求体时 content-length 按列的位置写请求体长度；没列时放最后；没有请求体时列了也不写。
	got = orderHeaders(req, []string{"accept", "host", "content-length", "version"}, 12)
	if got[1] != (Header{"host", "chatgpt.com"}) || got[2] != (Header{"content-length", "12"}) {
		t.Fatalf("content-length 位置不对：%v", got)
	}
	if got = orderHeaders(req, []string{"host"}, 3); got[len(got)-1] != (Header{"content-length", "3"}) {
		t.Fatalf("没列 content-length 时应放最后：%v", got)
	}
	for _, h := range orderHeaders(req, []string{"content-length", "host"}, -1) {
		if h.Name == "content-length" {
			t.Fatalf("没有请求体不应写 content-length")
		}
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
	resp, err := roundTripOrdered(context.Background(), conn, req, orderHeaders(req, []string{"authorization", "accept-encoding", "host"}, -1), nil)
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

// 带请求体的 POST 经 http.Client 发出：请求头照顺序，content-length 在列出的位置，请求体原样跟在后面。
func TestOrderedTransportPostBody(t *testing.T) {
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
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			got <- "bad request: " + err.Error()
			return
		}
		body, _ := io.ReadAll(req.Body)
		got <- req.Header.Get("Content-Type") + "|" + req.Header.Get("Content-Length") + "|" + string(body)
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}()
	raw := make(chan []byte, 1)
	tr := &orderedTransport{base: http.DefaultTransport.(*http.Transport).Clone(),
		dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
			if err != nil {
				return nil, err
			}
			return &recordConn{Conn: c, wrote: raw}, nil
		}}
	ctx := WithHeaderOrder(context.Background(), []string{"content-type", "host", "content-length"})
	resp, err := Post(ctx, &http.Client{Transport: tr}, "https://auth.example/oauth/token", []byte(`{"a":1}`), func(h http.Header) {
		h.Set("Content-Type", "application/json")
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Fatalf("响应：%q", b)
	}
	if g := <-got; g != `application/json|7|{"a":1}` {
		t.Fatalf("服务器收到：%s", g)
	}
	want := "POST /oauth/token HTTP/1.1\r\ncontent-type: application/json\r\nhost: auth.example\r\ncontent-length: 7\r\n\r\n{\"a\":1}"
	if w := string(<-raw); w != want {
		t.Fatalf("写出的请求：\n%q\n应为\n%q", w, want)
	}
}

// recordConn 记下第一次写出的字节（writeRequest 一次写完请求头，请求体另写一次，这里合起来记前两次）。
type recordConn struct {
	net.Conn
	buf   []byte
	n     int
	wrote chan []byte
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.buf = append(c.buf, p...)
	if c.n++; c.n == 2 {
		c.wrote <- c.buf
	}
	return c.Conn.Write(p)
}
