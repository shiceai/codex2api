package outbound

// 按请求指定请求头顺序：Route 的各个客户端（Control、Data、WS）都包一层 orderedTransport。请求的 ctx 带了
// WithHeaderOrder 时，这个请求不经 net/http 写出，而是按出口和指纹自己拨号、照给定的顺序和大小写写 HTTP/1.1（官方客户端
// 的写法见 ordered.go 文件头）；没带的照旧交给 net/http。这样上游适配不用拿到 Route，照常用 *http.Client 发请求，
// 只在 ctx 上标出顺序；WebSocket 库经 *http.Client 握手时也一样（101 时响应体就是这条连接，由库接管）。

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

type headerOrderKey struct{}

// WithHeaderOrder 让带着这个 ctx 的 https 请求经出口的客户端发出时按 names 的顺序、原样大小写写请求头：每个名字取
// req.Header 里同名（不分大小写）的值，没有就跳过；名字是 host、content-length（任意大小写）的位置写 Host 和请求体
// 长度（没有请求体时不写）。req.Header 里没列到的头按小写名字排在后面，没列 host、content-length 时它们放最后。
// 不再自动加任何头（net/http 会补 User-Agent、Accept-Encoding）。每次新拨一条连接，不复用；响应按 Content-Encoding
// （gzip、zstd）解压。
func WithHeaderOrder(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, headerOrderKey{}, names)
}

// orderedTransport 在请求带了 WithHeaderOrder 时自己发，否则交给 base。dial 连到 addr 并完成 TLS 握手（经出口、按指纹）。
type orderedTransport struct {
	base *http.Transport
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newOrderedTransport(base *http.Transport, proxy *url.URL, fp *Fingerprint, dialTimeout time.Duration, count *trafficCounter) *orderedTransport {
	d := &fpDialer{proxy: proxy, fp: fp, net: tcpDialer{Dialer: net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}, count: count}}
	return &orderedTransport{base: base, dial: d.dialTLSContext}
}

func (t *orderedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	names, ok := req.Context().Value(headerOrderKey{}).([]string)
	if !ok || req.URL.Scheme != "https" {
		return t.base.RoundTrip(req)
	}
	var body []byte
	bodyLen := -1
	if req.Body != nil && req.Body != http.NoBody {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, &NotSentError{Err: err}
		}
		body, bodyLen = b, len(b)
	}
	ctx := req.Context()
	conn, err := t.dial(ctx, "tcp", canonicalAddr(req.URL))
	if err != nil {
		return nil, &NotSentError{Err: err}
	}
	return roundTripOrdered(ctx, conn, req, orderHeaders(req, names, bodyLen), body)
}

// CloseIdleConnections 关掉 base 的空闲连接（自己发的请求不留连接）。
func (t *orderedTransport) CloseIdleConnections() { t.base.CloseIdleConnections() }

// orderHeaders 按 names 排好 req 的请求头（规则见 WithHeaderOrder）。bodyLen 是请求体长度，-1 表示没有请求体。
func orderHeaders(req *http.Request, names []string, bodyLen int) []Header {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	used := map[string]bool{}
	wroteLen := false
	var out []Header
	for _, name := range names {
		lc := strings.ToLower(name)
		if used[lc] {
			continue
		}
		used[lc] = true
		switch lc {
		case "host":
			out = append(out, Header{Name: name, Value: host})
			continue
		case "content-length":
			if bodyLen >= 0 {
				out = append(out, Header{Name: name, Value: strconv.Itoa(bodyLen)})
				wroteLen = true
			}
			continue
		}
		for _, v := range req.Header.Values(name) {
			out = append(out, Header{Name: name, Value: v})
		}
	}
	used["content-length"] = true // 长度按请求体算，不取 req.Header 里的
	var extra []string
	for k := range req.Header {
		if lc := strings.ToLower(k); !used[lc] {
			used[lc] = true
			extra = append(extra, lc)
		}
	}
	sort.Strings(extra)
	for _, lc := range extra {
		for _, v := range req.Header.Values(lc) {
			out = append(out, Header{Name: lc, Value: v})
		}
	}
	if !used["host"] {
		out = append(out, Header{Name: "host", Value: host})
	}
	if bodyLen >= 0 && !wroteLen {
		out = append(out, Header{Name: "content-length", Value: strconv.Itoa(bodyLen)})
	}
	return out
}

// roundTripOrdered 在已连上的 conn 上写请求、读响应头。101 时响应体是这条连接（先读完已缓冲的字节），ctx 只管到这里；
// 其他状态的响应体按 Content-Encoding 解压，关闭时关连接。和拨号分开，便于不经 TLS 测试。
func roundTripOrdered(ctx context.Context, conn net.Conn, req *http.Request, headers []Header, body []byte) (*http.Response, error) {
	stop := watchContext(ctx, conn)
	if err := writeRequest(conn, req.Method, req.URL, headers, body); err != nil {
		stop()
		conn.Close()
		return nil, &NotSentError{Err: err}
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		stop()
		conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		stop()
		if err := ctx.Err(); err != nil { // 握手期间 ctx 结束过，连接的截止时间已被设到过去
			conn.Close()
			return nil, err
		}
		resp.Body = &upgradedConn{Conn: conn, r: br}
		return resp, nil
	}
	resp.Body = &connBody{body: resp.Body, conn: conn, stop: stop}
	if err := decodeResponse(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// upgradedConn 是升级（101）后交给 WebSocket 库的连接：读的时候先读读响应头时已缓冲的字节。
type upgradedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *upgradedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// decodeResponse 按 Content-Encoding 给响应体包一层解压（gzip、zstd），去掉这个头（和 net/http 自动解压时一样）；
// 没有或认不出时不动。
func decodeResponse(resp *http.Response) error {
	body, ok, err := DecodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil || !ok {
		return err
	}
	resp.Body = body
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

// DecodeBody 按 encoding（gzip、zstd）给 body 包一层解压，ok 表示包了；没有或认不出时原样返回 body。关闭时连同 body
// 一起关。
func DecodeBody(encoding string, body io.ReadCloser) (rc io.ReadCloser, ok bool, err error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip":
		gz, err := gzip.NewReader(body)
		if err != nil {
			return nil, false, err
		}
		return &decodedBody{r: gz, closers: []io.Closer{gz, body}}, true, nil
	case "zstd":
		d, err := zstd.NewReader(body)
		if err != nil {
			return nil, false, err
		}
		dr := d.IOReadCloser()
		return &decodedBody{r: dr, closers: []io.Closer{dr, body}}, true, nil
	default:
		return body, false, nil
	}
}

// decodedBody 是解压后的响应体：读解压流，关闭时按顺序关解压器和底层响应体。
type decodedBody struct {
	r       io.Reader
	closers []io.Closer
}

func (b *decodedBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *decodedBody) Close() error {
	var first error
	for _, c := range b.closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
