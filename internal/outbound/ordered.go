package outbound

// 自己写 HTTP/1.1 请求：官方 Codex CLI（hyper）的请求头是全小写、顺序固定、Host 不在最前；Go 的 net/http 会把名字
// 改成首字母大写、按字母排序、Host 放第一。要让上游看到的请求头顺序和大小写也和官方一致，这里绕开 net/http，自己按
// 给定的有序表写请求行和请求头，响应仍用 http.ReadResponse 解析（分块、长度、keep-alive 都交给标准库）。
//
// 不复用连接：每次新拨一条（含代理、uTLS 指纹握手），响应体读完关连接。官方客户端也是这样：离线实抓 CLI 0.177.1
// （2026-12-14），HTTP 生成请求间隔 3 秒、30 秒都新开一条连接，流读完马上关（服务端保持连接时也一样），一轮里并发的
// 请求也各开一条。所以这里不加连接池。请求没写完就失败的包成 NotSentError（可安全重发）。

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Header 是一个要按顺序、按原样大小写写出的请求头。
type Header struct {
	Name  string
	Value string
}

// PostOrdered 用这个出口（含代理和 TLS 指纹）发一个 HTTP/1.1 请求，请求头按 headers 的顺序和大小写原样写出（host、
// content-length 等也由调用方放进 headers，位置照实抓）。method 一般是 POST（GET 时 body 传 nil）。拿到响应（含非 2xx）
// 就返回，响应体关闭时关连接。
func (r *Route) PostOrdered(ctx context.Context, method, rawURL string, body []byte, headers []Header) (*http.Response, ConnInfo, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, ConnInfo{}, err
	}
	addr := canonicalAddr(u)
	d := &fpDialer{proxy: r.proxy, fp: r.httpFP, net: tcpDialer{Dialer: net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, count: r.count}}
	start := time.Now()
	conn, err := d.dialTLSContext(ctx, "tcp", addr)
	if err != nil {
		// 没拨通上游（或代理），请求没发出，可安全重发。代理故障的 ProxyError 原样裹进去，分类能认出来。
		return nil, ConnInfo{}, &NotSentError{Err: err}
	}
	wait := time.Since(start)
	// ctx 取消（超时、客户端断开、上层 cancel）时给连接设一个已过去的截止时间，解除阻塞的读写。
	stop := watchContext(ctx, conn)
	return finishOrdered(conn, wait, stop, method, u, headers, body)
}

// finishOrdered 在已连上的 conn 上写请求、读响应，包好响应体（关闭时关连接）。和拨号分开，便于不经 TLS 测试。
func finishOrdered(conn net.Conn, wait time.Duration, stop func(), method string, u *url.URL, headers []Header, body []byte) (*http.Response, ConnInfo, error) {
	if err := writeRequest(conn, method, u, headers, body); err != nil {
		stop()
		conn.Close()
		return nil, ConnInfo{Wait: wait}, &NotSentError{Err: err}
	}
	sentAt := time.Now()
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		stop()
		conn.Close()
		// 请求已整个写出去了，上游可能已处理，不当作没发出。
		return nil, ConnInfo{Wait: wait, SentAt: sentAt}, err
	}
	resp.Body = &connBody{body: resp.Body, conn: conn, stop: stop}
	return resp, ConnInfo{Wait: wait, SentAt: sentAt}, nil
}

// writeRequest 写请求行和按序的请求头（再写 body）。名字和取值原样写，不做规范化。
func writeRequest(w io.Writer, method string, u *url.URL, headers []Header, body []byte) error {
	var b strings.Builder
	b.WriteString(method)
	b.WriteByte(' ')
	b.WriteString(u.RequestURI())
	b.WriteString(" HTTP/1.1\r\n")
	for _, h := range headers {
		b.WriteString(h.Name)
		b.WriteString(": ")
		b.WriteString(h.Value)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	return nil
}

// canonicalAddr 取 URL 的 host:port，没写端口时按协议补（https 443、http 80）。
func canonicalAddr(u *url.URL) string {
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	}
	return net.JoinHostPort(host, port)
}

// watchContext 在 ctx 结束时给连接设已过去的截止时间，解除阻塞的读写；返回的 stop 停掉监视（读完或出错时调用，调用多次无妨）。
// stop 返回时监视已经退出：之后 ctx 再结束也不会动这条连接。
func watchContext(ctx context.Context, conn net.Conn) (stop func()) {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			conn.SetDeadline(time.Now().Add(-time.Second))
		case <-done:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		<-exited
	}
}

// connBody 是 PostOrdered 响应的 body：读底层响应体，关闭时停掉 ctx 监视并关连接（不复用）。
type connBody struct {
	body io.ReadCloser
	conn net.Conn
	stop func()
}

func (b *connBody) Read(p []byte) (int, error) { return b.body.Read(p) }

func (b *connBody) Close() error {
	b.stop()
	err := b.body.Close()
	if cerr := b.conn.Close(); err == nil {
		err = cerr
	}
	return err
}
