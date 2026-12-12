package outbound

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestWriteRequest 验证自己写的 HTTP/1.1 请求：请求行、请求头按给定顺序和原样大小写、CRLF、空行、请求体。
func TestWriteRequest(t *testing.T) {
	u, _ := url.Parse("https://chatgpt.com/backend-api/codex/responses")
	headers := []Header{
		{"x-codex-exclude", "tools,usage.attribution"},
		{"accept", "text/event-stream"},
		{"content-encoding", "zstd"},
		{"authorization", "Bearer tok"},
		{"user-agent", "codex_cli_rs/1.0.0 (Debian 12.0.0; x86_64) xterm-256color (codex_cli_rs; 1.0.0)"},
		{"host", "chatgpt.com"},
		{"content-length", "3"},
	}
	var b strings.Builder
	if err := writeRequest(&b, "POST", u, headers, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	want := "POST /backend-api/codex/responses HTTP/1.1\r\n" +
		"x-codex-exclude: tools,usage.attribution\r\n" +
		"accept: text/event-stream\r\n" +
		"content-encoding: zstd\r\n" +
		"authorization: Bearer tok\r\n" +
		"user-agent: codex_cli_rs/1.0.0 (Debian 12.0.0; x86_64) xterm-256color (codex_cli_rs; 1.0.0)\r\n" +
		"host: chatgpt.com\r\n" +
		"content-length: 3\r\n" +
		"\r\n" +
		"abc"
	if b.String() != want {
		t.Fatalf("请求字节不对：\n%q\n应为\n%q", b.String(), want)
	}
}

// TestWriteRequestGET 验证 GET（无 body）带查询串。
func TestWriteRequestGET(t *testing.T) {
	u, _ := url.Parse("https://chatgpt.com/backend-api/codex/models?client_version=1.0.0")
	var b strings.Builder
	if err := writeRequest(&b, "GET", u, []Header{{"host", "chatgpt.com"}}, nil); err != nil {
		t.Fatal(err)
	}
	want := "GET /backend-api/codex/models?client_version=1.0.0 HTTP/1.1\r\nhost: chatgpt.com\r\n\r\n"
	if b.String() != want {
		t.Fatalf("GET 请求字节不对：\n%q\n应为\n%q", b.String(), want)
	}
}

// TestFinishOrdered 不经 TLS 验证读响应、关连接：本地裸 TCP 服务记下收到的请求、回一个 200，再确认关闭响应体会关连接。
func TestFinishOrdered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type result struct {
		head string
		eof  bool
	}
	ch := make(chan result, 1)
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
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
		// 等客户端关连接（connBody.Close 关 conn）：再读应得到 EOF。
		_, rerr := br.ReadByte()
		ch <- result{head: head.String(), eof: rerr == io.EOF}
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("http://" + ln.Addr().String() + "/x")
	headers := []Header{{"host", u.Host}, {"content-length", "0"}}
	resp, info, err := finishOrdered(conn, 5*time.Millisecond, func() {}, "POST", u, headers, nil)
	if err != nil {
		t.Fatalf("finishOrdered: %v", err)
	}
	if resp.StatusCode != 200 || info.SentAt.IsZero() {
		t.Fatalf("status=%d sentAt=%v", resp.StatusCode, info.SentAt)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hi" {
		t.Fatalf("body=%q", body)
	}
	resp.Body.Close()

	select {
	case r := <-ch:
		if !strings.HasPrefix(r.head, "POST /x HTTP/1.1\r\nhost: ") {
			t.Fatalf("服务端收到的请求头不对：%q", r.head)
		}
		if !r.eof {
			t.Fatalf("关闭响应体应关连接（服务端应读到 EOF）")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("超时没收到服务端结果")
	}
}

// TestWatchContextCancel 验证 ctx 取消后连接读会被解除阻塞（设了已过去的截止时间）。
func TestWatchContextCancel(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	ctx, cancel := context.WithCancel(context.Background())
	stop := watchContext(ctx, c1)
	defer stop()
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	one := make([]byte, 1)
	_, err := c1.Read(one) // 没数据会一直阻塞，ctx 取消后应返回超时错误
	if err == nil {
		t.Fatal("ctx 取消后读应出错")
	}
}
