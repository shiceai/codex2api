package outbound

// TLS 指纹出网：按抓到的官方客户端原始 ClientHello 还原 TLS 握手，让上游看到的 JA3、JA4 和官方客户端一致。
// 和上游无关：指纹数据（抓到的 ClientHello 字节）由上游适配提供，这里只负责用 uTLS 还原握手、经出口（直连或代理）连上游。
//
// 为什么要自己拨号：Go 的 http.Transport 设了 DialTLSContext 后就不再处理代理，所以代理（HTTP CONNECT、SOCKS5）
// 要在这里自己连；好处是 TLS 握手完全由 uTLS 控制。官方客户端的 HTTP 和 WebSocket 都不协商 ALPN，还原出的连接也不带
// ALPN，net/http 据此走 HTTP/1.1（正是官方的用法）。

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http/httpproxy"
	xproxy "golang.org/x/net/proxy"
)

// Fingerprint 是一次出网连接要还原的 TLS 指纹。ID 用作连接池的缓存键（同一出口同一指纹的连接才复用）；
// Raw 是抓到的原始 ClientHello（含 5 字节 TLS 记录头），用 uTLS 的 Fingerprinter 还原成握手规格。
// Fingerprint 为 nil 时用 Go 默认 TLS（模拟上游、测试用）。
type Fingerprint struct {
	ID  string
	Raw []byte
	// RustlsOrder 为 true 时每次握手按 rustls 的规则用新的随机种子重排扩展顺序（抓的是 rustls 的握手时打开，见 rustls.go）。
	RustlsOrder bool
}

// spec 把抓到的 ClientHello 还原成 uTLS 规格。每次新建（规格里含可变状态，不跨连接共享）。
func (f *Fingerprint) spec() (*utls.ClientHelloSpec, error) {
	raw := f.Raw
	if f.RustlsOrder {
		var ok bool
		if raw, ok = rustlsShuffle(raw); !ok {
			return nil, fmt.Errorf("按 rustls 规则重排扩展失败：%s 的 ClientHello 格式不对", f.ID)
		}
	}
	fp := &utls.Fingerprinter{AllowBluntMimicry: true}
	s, err := fp.FingerprintClientHello(raw)
	if err != nil {
		return nil, fmt.Errorf("还原 ClientHello 失败：%w", err)
	}
	return s, nil
}

// dialTLS 在已连上的 raw 连接上按指纹做 uTLS 握手，sni 是服务器名；fp 为 nil 时用 Go 默认 TLS。
func dialTLS(ctx context.Context, raw net.Conn, sni string, fp *Fingerprint) (net.Conn, error) {
	if fp == nil {
		c := tls.Client(raw, &tls.Config{ServerName: sni})
		if err := c.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		return c, nil
	}
	s, err := fp.spec()
	if err != nil {
		raw.Close()
		return nil, err
	}
	// 不设 NextProtos：抓到的规格里本就没有 ALPN，还原出的连接也不带，net/http 走 HTTP/1.1。
	c := utls.UClient(raw, &utls.Config{ServerName: sni}, utls.HelloCustom)
	if err := c.ApplyPreset(s); err != nil {
		raw.Close()
		return nil, fmt.Errorf("套用 ClientHello 规格失败：%w", err)
	}
	if err := c.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

// fpDialer 按出口（直连或代理）连上游并做指纹 TLS 握手，用作 http.Transport.DialTLSContext。
type fpDialer struct {
	proxy *url.URL // nil 为直连
	fp    *Fingerprint
	net   tcpDialer // 到代理（或直连时到上游）的 TCP 拨号，经代理时计流量
}

// dialTLSContext 连到 addr（host:port）并完成 TLS 握手。代理在这里自己连（见文件头）。
func (d *fpDialer) dialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	raw, err := d.dialRaw(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return dialTLS(ctx, raw, host, d.fp)
}

// dialRaw 连到 addr，必要时经代理。没有账号绑定代理时，和非指纹路径一样认环境代理（HTTP_PROXY、HTTPS_PROXY、
// NO_PROXY）——设了 DialTLSContext 后 http.Transport 自己不再处理代理，所以这里要补上。代理故障包成 ProxyError（不回落直连）。
func (d *fpDialer) dialRaw(ctx context.Context, network, addr string) (net.Conn, error) {
	proxy := d.proxy
	if proxy == nil {
		proxy = envProxy(addr)
	}
	if proxy == nil {
		return d.net.DialContext(ctx, network, addr)
	}
	switch proxy.Scheme {
	case "socks5", "socks5h":
		return d.dialSOCKS(ctx, proxy, network, addr)
	case "http", "https":
		return d.dialHTTPConnect(ctx, proxy, addr)
	default:
		return nil, &ProxyError{Err: fmt.Errorf("不支持的代理协议 %q", proxy.Scheme)}
	}
}

// envProxy 按环境变量给出 addr（host:port）该走的代理，没有或被 NO_PROXY 排除时返回 nil。每次现读环境，和 net/http
// 的 ProxyFromEnvironment 规则一致（上游都是 https，按 https 判）。
func envProxy(addr string) *url.URL {
	u, err := httpproxy.FromEnvironment().ProxyFunc()(&url.URL{Scheme: "https", Host: addr})
	if err != nil {
		return nil
	}
	return u
}

// dialSOCKS 经 SOCKS5 代理连 addr（域名交给代理解析，和直连模式一致）。
func (d *fpDialer) dialSOCKS(ctx context.Context, proxy *url.URL, network, addr string) (net.Conn, error) {
	var auth *xproxy.Auth
	if u := proxy.User; u != nil {
		pw, _ := u.Password()
		auth = &xproxy.Auth{User: u.Username(), Password: pw}
	}
	pd, err := xproxy.SOCKS5(network, proxy.Host, auth, &d.net)
	if err != nil {
		return nil, &ProxyError{Err: err}
	}
	conn, err := pd.(xproxy.ContextDialer).DialContext(ctx, network, addr)
	if err != nil {
		return nil, &ProxyError{Err: err}
	}
	return conn, nil
}

// dialHTTPConnect 经 HTTP(S) 代理用 CONNECT 隧道连 addr。https 代理先对代理做普通 TLS（到代理这一跳的指纹不重要）。
func (d *fpDialer) dialHTTPConnect(ctx context.Context, proxy *url.URL, addr string) (net.Conn, error) {
	conn, err := d.net.DialContext(ctx, "tcp", proxy.Host)
	if err != nil {
		return nil, &ProxyError{Err: err}
	}
	if proxy.Scheme == "https" {
		host, _, _ := net.SplitHostPort(proxy.Host)
		tc := tls.Client(conn, &tls.Config{ServerName: host})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, &ProxyError{Err: err}
		}
		conn = tc
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: make(http.Header)}
	if u := proxy.User; u != nil {
		req.SetBasicAuth(u.Username(), passwordOf(u))
		req.Header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
		req.Header.Del("Authorization")
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, &ProxyError{Err: err}
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, &ProxyError{Err: err}
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, &ProxyError{Err: fmt.Errorf("代理拒绝连接：%s", resp.Status)}
	}
	if br.Buffered() > 0 {
		return &prefixConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func passwordOf(u *url.Userinfo) string {
	pw, _ := u.Password()
	return pw
}

// prefixConn 是 CONNECT 响应后缓冲里还剩数据时的连接：先读缓冲，再读底层连接（正常不会有，稳妥起见）。
type prefixConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// newFingerprintTransport 构造带指纹 TLS 的数据面 Transport：连接按出口和指纹分别复用。
func newFingerprintTransport(proxy *url.URL, fp *Fingerprint, count *trafficCounter) *http.Transport {
	d := &fpDialer{proxy: proxy, fp: fp, net: tcpDialer{Dialer: net.Dialer{Timeout: 10 * time.Second, KeepAlive: 60 * time.Second}, count: count}}
	return &http.Transport{
		DialTLSContext:        d.dialTLSContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		MaxConnsPerHost:       20,
		IdleConnTimeout:       10 * time.Minute,
		ExpectContinueTimeout: time.Second,
	}
}

// newFingerprintControlTransport 同上，但用控制面的超时（额度、模型目录、令牌刷新）。
func newFingerprintControlTransport(proxy *url.URL, fp *Fingerprint, count *trafficCounter) *http.Transport {
	d := &fpDialer{proxy: proxy, fp: fp, net: tcpDialer{Dialer: net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, count: count}}
	return &http.Transport{
		DialTLSContext:        d.dialTLSContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}
