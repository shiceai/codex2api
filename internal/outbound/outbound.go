// Package outbound 是对上游的出网：账号绑定的代理（地址校验、按代理复用连接）、代理故障和"请求没发出"的错误类型。
// 和上游无关，上游适配只拿到对应出口的 http.Client。
//
// 账号绑定的代理：这个账号的控制面（额度、模型目录）和数据面请求都经它出网。每个出口一对 HTTP 客户端（控制面、
// 数据面），连接按出口分别复用。代理只在 TCP 层转发，TLS 端到端，上游看到的 TLS 指纹和 HTTP/2 与直连相同。
// 连不上代理时报 ProxyError，不回落直连。代理为空串时直连（进程设了 HTTPS_PROXY 等环境变量时走它）。
package outbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProxyError 表示请求没能经账号绑定的代理连到上游：连不上代理、SOCKS 握手失败，或代理拒绝 CONNECT。
type ProxyError struct {
	Err error
}

func (e *ProxyError) Error() string { return "proxy: " + e.Err.Error() }
func (e *ProxyError) Unwrap() error { return e.Err }

// IsProxyError 报告错误是否是代理故障（请求没到达上游）。Go 把连不上代理包装成 Op 为 proxyconnect 的
// net.OpError，SOCKS 握手失败的 Op 以 socks 开头；CONNECT 被拒由 RejectProxyConnect 转成 ProxyError。
func IsProxyError(err error) bool {
	var pe *ProxyError
	if errors.As(err, &pe) {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe) && (oe.Op == "proxyconnect" || strings.HasPrefix(oe.Op, "socks"))
}

// NotSentError 表示请求没发到上游就失败了：连不上代理或上游、TLS 握手失败或超时、发送中途断开。上游没收到完整的请求，
// 不会处理也不会计量，重发是安全的。Error 和原错误相同，errors.As 能取到里面的原错误（如 ProxyError）。
type NotSentError struct {
	Err error
}

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

// IsNotSent 报告错误是不是请求没发到上游就失败了（见 NotSentError）。
func IsNotSent(err error) bool {
	var ne *NotSentError
	return errors.As(err, &ne)
}

// Post 向上游 POST 一个请求，请求头由 setHeaders 设置。拿到响应（含非 2xx）就返回；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError：请求整个写完（HTTP/1 写完请求体、HTTP/2 发出结束标记）才算发到了上游，
// 之前失败的（包括写到一半）上游不会处理。
func Post(ctx context.Context, hc *http.Client, url string, body []byte, setHeaders func(http.Header)) (*http.Response, error) {
	resp, _, err := PostConn(ctx, hc, url, body, setHeaders)
	return resp, err
}

// PostConn 同 Post，另外记下这次用的连接（见 ConnInfo），生成请求用它把连接情况记进用量。
func PostConn(ctx context.Context, hc *http.Client, url string, body []byte, setHeaders func(http.Header)) (*http.Response, ConnInfo, error) {
	// 跟踪回调可能在 HTTP/2 的写协程里调用，用原子量。
	var sentAt, gotAt atomic.Int64
	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
			gotAt.Store(time.Now().UnixNano())
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sentAt.Store(time.Now().UnixNano())
			}
		},
	})
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, ConnInfo{}, err
	}
	setHeaders(hreq.Header)
	start := time.Now()
	resp, err := hc.Do(hreq)
	if err != nil && sentAt.Load() == 0 {
		return nil, ConnInfo{}, &NotSentError{Err: err}
	}
	conn := ConnInfo{Reused: reused.Load()}
	if t := gotAt.Load(); t != 0 {
		conn.Wait = time.Unix(0, t).Sub(start)
	}
	if t := sentAt.Load(); t != 0 {
		conn.SentAt = time.Unix(0, t)
	}
	return resp, conn, err
}

// ConnInfo 是一次请求用的连接。Reused 表示复用了已有的连接；Wait 是取得连接的用时，新建时含连代理、TLS 握手
// （经代理时要多几个往返），复用时接近 0；SentAt 是请求整个发完的时间，从它到收到响应头是上游处理加一个往返。
// SentAt 为零值表示没记到（请求没发完）。
type ConnInfo struct {
	Reused bool
	Wait   time.Duration
	SentAt time.Time
}

// ProxySchemes 是支持的代理协议，都由 net/http 原生处理。Go 的 socks5 和 socks5h 行为相同：
// 都把目标域名交给代理解析，不在本机查 DNS。
var ProxySchemes = []string{"http", "https", "socks5", "socks5h"}

// ParseProxy 校验代理地址：协议在 ProxySchemes 里，带主机和端口，不带路径。
func ParseProxy(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("代理地址格式不对")
	}
	ok := false
	for _, s := range ProxySchemes {
		ok = ok || u.Scheme == s
	}
	if !ok {
		return nil, fmt.Errorf("不支持的代理协议 %q，可用 http、https、socks5、socks5h", u.Scheme)
	}
	if u.Hostname() == "" || u.Port() == "" {
		return nil, fmt.Errorf("代理地址要有主机和端口")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("代理地址不能带路径或参数")
	}
	return u, nil
}

// RejectProxyConnect 把代理对 CONNECT 的非 200 响应（如 407 认证失败）转成 ProxyError，
// 用作 http.Transport 的 OnProxyConnectResponse。
func RejectProxyConnect(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
	if res.StatusCode != http.StatusOK {
		return &ProxyError{Err: fmt.Errorf("代理拒绝连接：%s", res.Status)}
	}
	return nil
}

// Route 是一个出口（直连或某个代理）上的 HTTP 客户端。带 TLS 指纹时 WS 的指纹和 HTTP 不同（HTTP 走系统 TLS、
// WebSocket 走 rustls），所以数据面分成 Data（HTTP，含流式和回落）和 WS（WebSocket 握手）两个客户端；不带指纹时
// WS 和 Data 相同。
type Route struct {
	Control *http.Client // 控制面（额度、模型目录等）：整体超时 30 秒
	Data    *http.Client // 数据面 HTTP：不设整体超时，按请求 ctx 控制（流式需要长连接）
	WS      *http.Client // 数据面 WebSocket 握手：带指纹时用 WS 的指纹，否则同 Data
	// 以下给自己写 HTTP/1.1 的有序请求用（见 PostOrdered）：按同样的出口和指纹直接拨号，绕开 net/http 的头规范化。
	proxy  *url.URL     // nil 为直连（或走环境代理）
	httpFP *Fingerprint // HTTP 路径的 TLS 指纹，nil 为 Go 默认 TLS
	count  *trafficCounter
}

// Routes 按出口和指纹缓存 Route，同一出口同一指纹的连接才复用；经代理的连接按代理计流量（见 Traffic）。可并发使用。
type Routes struct {
	m       sync.Map // 缓存键（出口 + 指纹 ID）→ *Route
	traffic Traffic
}

// NewRoutes 构造出口缓存。
func NewRoutes() *Routes {
	return &Routes{}
}

// Traffic 返回各代理的流量计数。
func (rs *Routes) Traffic() *Traffic {
	return &rs.traffic
}

// Get 返回经 proxy 出网、不带 TLS 指纹（Go 默认 TLS）的客户端，空串为直连。代理地址不合法时返回 ProxyError。
func (rs *Routes) Get(proxy string) (*Route, error) {
	return rs.GetFP(proxy, nil, nil)
}

// GetFP 返回经 proxy 出网、HTTP 用 httpFP、WebSocket 用 wsFP 还原握手的客户端，空串为直连。指纹为 nil 时那部分用
// Go 默认 TLS。同一出口同一对指纹复用同一组连接。代理地址不合法时返回 ProxyError。
func (rs *Routes) GetFP(proxy string, httpFP, wsFP *Fingerprint) (*Route, error) {
	key := proxy + "\x00" + fpID(httpFP) + "\x00" + fpID(wsFP)
	if v, ok := rs.m.Load(key); ok {
		return v.(*Route), nil
	}
	var fixed func(*http.Request) (*url.URL, error)
	var pu *url.URL
	var count *trafficCounter // 直连不计流量
	if proxy == "" {
		fixed = http.ProxyFromEnvironment
	} else {
		u, err := ParseProxy(proxy)
		if err != nil {
			return nil, &ProxyError{Err: err}
		}
		pu = u
		fixed = http.ProxyURL(u)
		count = rs.traffic.counter(proxy)
	}
	// 各客户端都包一层 orderedTransport：请求带了 WithHeaderOrder 时按同样的出口和指纹自己写请求。
	r := &Route{
		Control: &http.Client{Timeout: 30 * time.Second,
			Transport: newOrderedTransport(controlTransport(fixed, pu, httpFP, count), pu, httpFP, 30*time.Second, count)},
		Data:   &http.Client{Transport: newOrderedTransport(dataTransport(fixed, pu, httpFP, count), pu, httpFP, 10*time.Second, count)},
		proxy:  pu,
		httpFP: httpFP,
		count:  count,
	}
	if wsFP == nil && httpFP == nil {
		r.WS = r.Data
	} else {
		r.WS = &http.Client{Transport: newOrderedTransport(dataTransport(fixed, pu, wsFP, count), pu, wsFP, 10*time.Second, count)}
	}
	v, _ := rs.m.LoadOrStore(key, r)
	return v.(*Route), nil
}

// controlTransport、dataTransport 按有没有指纹选普通 Transport 还是指纹 Transport。
// count 是这个出口的流量计数，直连为 nil。
func controlTransport(env func(*http.Request) (*url.URL, error), proxy *url.URL, fp *Fingerprint, count *trafficCounter) *http.Transport {
	if fp == nil {
		return newControlTransport(env, count)
	}
	return newFingerprintControlTransport(proxy, fp, count)
}

func dataTransport(env func(*http.Request) (*url.URL, error), proxy *url.URL, fp *Fingerprint, count *trafficCounter) *http.Transport {
	if fp == nil {
		return newDataTransport(env, count)
	}
	return newFingerprintTransport(proxy, fp, count)
}

func fpID(fp *Fingerprint) string {
	if fp == nil {
		return ""
	}
	return fp.ID
}

// Forget 丢掉经 proxy 出网的客户端并关闭它的空闲连接。代理被删除或改了地址后调用，否则旧地址的
// 连接池一直留在内存里。正在进行的请求不受影响；之后再用到这个地址会重新创建，所以多调用一次也无妨。
func (rs *Routes) Forget(proxy string) {
	if proxy == "" {
		return
	}
	prefix := proxy + "\x00"
	rs.m.Range(func(k, v any) bool {
		if ks, _ := k.(string); strings.HasPrefix(ks, prefix) {
			if r, ok := v.(*Route); ok {
				r.Control.CloseIdleConnections()
				r.Data.CloseIdleConnections()
				r.WS.CloseIdleConnections()
			}
			rs.m.Delete(k)
		}
		return true
	})
}

// newControlTransport 构造控制面的 Transport：取值与 http.DefaultTransport 相同（直连时控制面就用它），
// 只换代理。显式构造，不 Clone 全局的 DefaultTransport（用过之后带着填好的 TLS 配置）。
func newControlTransport(proxy func(*http.Request) (*url.URL, error), count *trafficCounter) *http.Transport {
	return &http.Transport{
		Proxy:                  proxy,
		OnProxyConnectResponse: RejectProxyConnect,
		DialContext:            (&tcpDialer{Dialer: net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, count: count}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           100,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  time.Second,
	}
}

// newDataTransport 构造数据面的 Transport：Go 默认 TLS 配置、允许 HTTP/2。
//
// 未实抓核对：和官方客户端的 TLS 指纹、HTTP 版本是否一致，由各上游适配对照实抓核对。
func newDataTransport(proxy func(*http.Request) (*url.URL, error), count *trafficCounter) *http.Transport {
	return &http.Transport{
		Proxy:                  proxy,
		OnProxyConnectResponse: RejectProxyConnect,
		DialContext:            (&tcpDialer{Dialer: net.Dialer{Timeout: 10 * time.Second, KeepAlive: 60 * time.Second}, count: count}).DialContext,
		ForceAttemptHTTP2:      true, // 自定义了 DialContext，要显式打开 HTTP/2
		TLSHandshakeTimeout:    10 * time.Second,
		MaxIdleConns:           100,
		MaxIdleConnsPerHost:    10,
		MaxConnsPerHost:        20,
		IdleConnTimeout:        10 * time.Minute,
		ExpectContinueTimeout:  time.Second,
	}
}
