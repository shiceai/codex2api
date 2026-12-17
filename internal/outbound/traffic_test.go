package outbound

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// relayCounter 是测试用的"代理"：把连上来的连接原样接到 target，数它从客户端收到（in）和发给客户端（out）的字节。
// 经 HTTP 代理请求 http 地址时 net/http 直接把请求发给代理，目标服务认带完整地址的请求行，所以原样转发就够了。
type relayCounter struct {
	in, out atomic.Int64
	// 接入时的 wg.Add 实际上先于 wait（连接接进来才有响应回去），但这个先后经网络传递，竞争检测器看不见，
	// 会把 Add 和 Wait 报成竞争；两边都在 mu 下做，检测器就能看到先后。
	mu sync.Mutex
	wg sync.WaitGroup
}

// wait 等代理那边的连接都关掉、字节数完。
func (rc *relayCounter) wait() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.wg.Wait()
}

func startRelay(t *testing.T, target string) (string, *relayCounter) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	rc := &relayCounter{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			rc.mu.Lock()
			rc.wg.Add(2)
			rc.mu.Unlock()
			go func() {
				defer rc.wg.Done()
				n, _ := io.Copy(up, c)
				rc.in.Add(n)
				up.Close()
			}()
			go func() {
				defer rc.wg.Done()
				n, _ := io.Copy(c, up)
				rc.out.Add(n)
				c.Close()
			}()
		}
	}()
	return "http://" + l.Addr().String(), rc
}

// 经代理的请求按代理计流量，和代理实际转发的字节一致；直连不计；Take 之后清零。
func TestTraffic(t *testing.T) {
	reply := strings.Repeat("y", 10_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	proxy, rc := startRelay(t, srv.Listener.Addr().String())

	routes := NewRoutes()
	post := func(proxy string) {
		t.Helper()
		rt, err := routes.Get(proxy)
		if err != nil {
			t.Fatal(err)
		}
		for _, hc := range []*http.Client{rt.Control, rt.Data} {
			resp, err := Post(context.Background(), hc, srv.URL, bytes.Repeat([]byte("x"), 5000), func(http.Header) {})
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := io.ReadAll(resp.Body); string(b) != reply {
				t.Fatalf("响应不对：%d 字节", len(b))
			}
			resp.Body.Close()
		}
	}
	post(proxy)
	post("") // 直连不计
	routes.Forget(proxy)
	rt, _ := routes.Get("")
	rt.Control.CloseIdleConnections()
	rt.Data.CloseIdleConnections()
	rc.wait()

	got := routes.Traffic().Take()
	if len(got) != 1 {
		t.Fatalf("只应有经代理的流量：%+v", got)
	}
	b := got[proxy]
	if b.Up != rc.in.Load() || b.Down != rc.out.Load() || b.Up < 2*5000 || b.Down < 2*10_000 {
		t.Fatalf("计数 %+v，代理转发的上行 %d、下行 %d", b, rc.in.Load(), rc.out.Load())
	}
	if again := routes.Traffic().Take(); len(again) != 0 {
		t.Fatalf("Take 之后应清零：%+v", again)
	}

	// 写库失败时放回去，下次 Take 再取；DialContext 给的拨号也计到同一个代理上。
	routes.Traffic().Put(proxy, Bytes{Up: 3, Down: 4})
	dial := routes.Traffic().DialContext(proxy, net.Dialer{})
	conn, err := dial(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET / HTTP/1.0\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, conn)
	conn.Close()
	if b := routes.Traffic().Take()[proxy]; b.Up != 3+18 || b.Down != 4+n {
		t.Fatalf("放回和自建拨号的计数 = %+v，读到 %d", b, n)
	}
}
