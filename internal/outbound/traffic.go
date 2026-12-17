package outbound

// 代理流量：经代理的连接在到代理的那一跳 TCP 上计数，发出的算上行、收到的算下行。数到的是代理实际转发的字节：
// 含代理握手（CONNECT、SOCKS5）、TLS 和压缩后的请求体，不含 TCP/IP 包头和重传。每次读写只多一次原子加法，
// 不加锁；直连不计。

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
)

// Bytes 是一段时间内的上行（发出）、下行（收到）字节数。
type Bytes struct {
	Up   int64
	Down int64
}

// Traffic 按代理地址累计流量，调用方定期 Take 取走落库。可并发使用。
type Traffic struct {
	m sync.Map // 代理地址 → *trafficCounter
}

type trafficCounter struct {
	up, down atomic.Int64
}

// counter 返回代理地址的计数器，没有时新建。代理改了地址或删掉后旧地址的计数器留着：还连着的连接继续计到这里，
// 下次 Take 照常取走。
func (t *Traffic) counter(proxy string) *trafficCounter {
	if v, ok := t.m.Load(proxy); ok {
		return v.(*trafficCounter)
	}
	v, _ := t.m.LoadOrStore(proxy, &trafficCounter{})
	return v.(*trafficCounter)
}

// Take 取出各代理自上次 Take 以来的流量并清零，没有流量的不列。
func (t *Traffic) Take() map[string]Bytes {
	out := map[string]Bytes{}
	t.m.Range(func(k, v any) bool {
		c := v.(*trafficCounter)
		if b := (Bytes{Up: c.up.Swap(0), Down: c.down.Swap(0)}); b.Up != 0 || b.Down != 0 {
			out[k.(string)] = b
		}
		return true
	})
	return out
}

// Put 把取走却没能记下的流量加回去（如写库失败），下次 Take 再取。
func (t *Traffic) Put(proxy string, b Bytes) {
	c := t.counter(proxy)
	c.up.Add(b.Up)
	c.down.Add(b.Down)
}

// DialContext 返回到代理的 TCP 拨号，连接按 proxy 计流量。给自己构造 http.Transport、经 proxy 出网的场合用（如测试代理）。
func (t *Traffic) DialContext(proxy string, d net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	td := &tcpDialer{Dialer: d, count: t.counter(proxy)}
	return td.DialContext
}

// tcpDialer 是到下一跳（代理，或直连时的上游）的 TCP 拨号；count 不为 nil 时连接计流量。实现 x/net/proxy 的
// Dialer 和 ContextDialer，SOCKS5 经它连代理。
type tcpDialer struct {
	net.Dialer
	count *trafficCounter
}

func (d *tcpDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, addr)
	if err != nil || d.count == nil {
		return conn, err
	}
	return &countedConn{Conn: conn, count: d.count}, nil
}

func (d *tcpDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

// countedConn 是计流量的连接：读到的字节记下行，写出的记上行。
type countedConn struct {
	net.Conn
	count *trafficCounter
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.count.down.Add(int64(n))
	}
	return n, err
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.count.up.Add(int64(n))
	}
	return n, err
}
