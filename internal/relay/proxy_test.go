package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/store"
)

// flakySocks 是测试用的最小 SOCKS5 代理（无认证，只支持 CONNECT 到 IPv4 地址），前 drop 个连接一接上就断开，
// 模拟代理偶发故障（客户端报 socks connect 失败）。返回代理地址。
func flakySocks(t *testing.T, drop int) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if int(n.Add(1)) <= drop {
				c.Close()
				continue
			}
			go serveSocks(c)
		}
	}()
	return "socks5://" + l.Addr().String()
}

func serveSocks(c net.Conn) {
	defer c.Close()
	buf := make([]byte, 256)
	// 问候：VER NMETHODS METHODS，回复不需要认证。
	if _, err := io.ReadFull(c, buf[:2]); err != nil {
		return
	}
	if _, err := io.ReadFull(c, buf[:buf[1]]); err != nil {
		return
	}
	_, _ = c.Write([]byte{5, 0})
	// 请求：VER CMD RSV ATYP(1) DST.ADDR(4) DST.PORT(2)
	if _, err := io.ReadFull(c, buf[:10]); err != nil || buf[3] != 1 {
		return
	}
	up, err := net.Dial("tcp", net.JoinHostPort(net.IP(buf[4:8]).String(), strconv.Itoa(int(buf[8])<<8|int(buf[9]))))
	if err != nil {
		_, _ = c.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go func() { _, _ = io.Copy(up, c) }()
	_, _ = io.Copy(c, up)
}

// bindProxy 给账号绑定代理并重新加载号池。
func (e *env) bindProxy(key, url string) {
	e.t.Helper()
	ctx := context.Background()
	p := &store.Proxy{Name: key, URL: url}
	if err := e.store.CreateProxy(ctx, e.enc, p); err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.SetAccountsProxy(ctx, map[int64]int64{e.ids[key]: p.ID}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.relay.Reload(ctx); err != nil {
		e.t.Fatal(err)
	}
}

// 代理偶发连不上（握手被断开）：不暂停账号，稍后同一账号再试一次成功，尝试列表里留着那次代理故障。
func TestProxyBlipRetried(t *testing.T) {
	e := newEnv(t, "a")
	e.bindProxy("a", flakySocks(t, 1))
	events := e.collectEvents()
	ctx := logx.WithRequestID(context.Background(), "r-proxy-blip")
	resp, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard})
	if err != nil {
		t.Fatalf("代理偶发故障后应重试成功：%v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	if paused := e.relay.Paused(); len(paused) != 0 {
		t.Fatalf("重试成功不应暂停账号：%v", paused)
	}
	rec, d := e.usageByRequest("r-proxy-blip")
	if rec.StatusCode != http.StatusOK || len(d.Attempts) != 2 || d.Attempts[0].Result != KindProxy ||
		d.Attempts[1].Result != "success" || d.Attempts[0].AccountID != e.ids["a"] || d.Attempts[1].AccountID != e.ids["a"] {
		t.Fatalf("应先记一次代理故障、再在同一账号成功：status %d attempts %+v", rec.StatusCode, d.Attempts)
	}
	if ev := events.of(EventProxyUnreachable); len(ev) != 1 || ev[0].ProxyID == 0 || ev[0].ProxyID != e.relay.pool.Accounts()[0].ProxyID {
		t.Fatalf("同号重试的代理故障也应报告是哪个代理：%+v", ev)
	}
}

// 代理一直连不上、别的账号都在额度冷却：同一账号试两次后暂停，回 503，
// 不按别的账号的冷却回 429 限流（Retry-After 会是好几天），用量记代理故障。
func TestProxyDownReturnsUnavailable(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.setCatalog("a", standard)
	e.setCatalog("b", standard)
	e.relay.pool.Cooldown(context.Background(), e.ids["b"], time.Now().Add(time.Hour), "quota_exhausted", standard)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close()
	e.bindProxy("a", dead)
	events := e.collectEvents()
	ctx := logx.WithRequestID(context.Background(), "r-proxy-down")
	_, err = e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard})
	var re *Error
	if !errors.As(err, &re) || re.Status != http.StatusServiceUnavailable || re.RetryAfter != 0 {
		t.Fatalf("应回 503 且不带 Retry-After，实际 %v", err)
	}
	if paused := e.relay.Paused(); paused[e.ids["a"]].IsZero() {
		t.Fatal("连续两次连不上代理应暂停账号")
	}
	if ev := events.of(EventProxyUnreachable); len(ev) != 2 {
		t.Fatalf("两次连不上代理都应报告：%+v", ev)
	}
	rec, d := e.usageByRequest("r-proxy-down")
	if rec.StatusCode != http.StatusServiceUnavailable || d.Error == nil || d.Error.Kind != KindProxy || len(d.Attempts) != 2 {
		t.Fatalf("用量应记 503 代理故障、两次尝试：status %d error %+v attempts %+v", rec.StatusCode, d.Error, d.Attempts)
	}
	for _, a := range d.Attempts {
		if a.Result != KindProxy || a.AccountID != e.ids["a"] {
			t.Fatalf("两次尝试都应是账号 a 的代理故障：%+v", d.Attempts)
		}
	}
}
