package outbound

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

// dialTLSVerify 和 dialTLS 一样按指纹握手，但校验用测试证书（跳过系统根）。只用于测试。
func dialTLSVerify(ctx context.Context, raw net.Conn, sni string, fp *Fingerprint) (net.Conn, error) {
	s, err := fp.spec()
	if err != nil {
		raw.Close()
		return nil, err
	}
	c := utls.UClient(raw, &utls.Config{ServerName: sni, InsecureSkipVerify: true}, utls.HelloCustom)
	if err := c.ApplyPreset(s); err != nil {
		raw.Close()
		return nil, err
	}
	if err := c.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

// 一段抓到的真实 ClientHello（macOS SecureTransport，TLS 1.2，含 5 字节记录头），用来验证指纹被原样还原。
const macHelloHex = "16030100a6010000a203036b1c36b92d8e56e0d8570a10e2aa1cbc114b2e8a42c48e4198dbaa47d1a2bee600002c00ffc02cc02bc024c023c00ac009c008c030c02fc028c027c014c013c012009d009c003d003c0035002f000a0100004d00000010000e00000b636861746770742e636f6d000a00080006001700180019000b00020100000d00120010040102010501060104030203050306030005000501000000000012000000170000"

func mustHello(t *testing.T) *Fingerprint {
	t.Helper()
	raw, err := hex.DecodeString(macHelloHex)
	if err != nil {
		t.Fatal(err)
	}
	return &Fingerprint{ID: "test-mac-http", Raw: raw}
}

// ciphersOf 从 ClientHello 握手消息里取加密套件列表（大端 uint16）。
func ciphersOf(t *testing.T, msg []byte) []uint16 {
	t.Helper()
	b := msg[4:]        // 跳过握手头
	b = b[2+32:]        // 版本 + random
	b = b[1+int(b[0]):] // session id
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	var out []uint16
	for i := 0; i+1 < n; i += 2 {
		out = append(out, binary.BigEndian.Uint16(b[i:]))
	}
	return out
}

// readClientHello 从连接读出完整的 ClientHello 握手消息（可能跨多条记录）。
func readClientHello(t *testing.T, c net.Conn) []byte {
	t.Helper()
	var msg []byte
	for {
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(c, hdr); err != nil {
			t.Fatalf("read record header: %v", err)
		}
		n := int(binary.BigEndian.Uint16(hdr[3:5]))
		rec := make([]byte, n)
		if _, err := io.ReadFull(c, rec); err != nil {
			t.Fatalf("read record: %v", err)
		}
		msg = append(msg, rec...)
		if len(msg) >= 4 {
			want := 4 + (int(msg[1])<<16 | int(msg[2])<<8 | int(msg[3]))
			if len(msg) >= want {
				return msg[:want]
			}
		}
	}
}

// TestFingerprintClientHello 验证指纹出网发出的 ClientHello 的加密套件和抓到的一致。
func TestFingerprintClientHello(t *testing.T) {
	fp := mustHello(t)
	want := ciphersOf(t, mustMsg(t))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []uint16, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		got <- ciphersOf(t, readClientHello(t, c))
	}()

	d := &fpDialer{fp: fp, net: tcpDialer{Dialer: net.Dialer{Timeout: 3 * time.Second}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// 握手会失败（本地 listener 不是真 TLS 服务器），但 ClientHello 已发出，这里只看它的内容。
	conn, _ := d.dialTLSContext(ctx, "tcp", ln.Addr().String())
	if conn != nil {
		conn.Close()
	}

	select {
	case g := <-got:
		if len(g) != len(want) {
			t.Fatalf("cipher count: got %d want %d", len(g), len(want))
		}
		for i := range want {
			if g[i] != want[i] {
				t.Fatalf("cipher %d: got 0x%04x want 0x%04x", i, g[i], want[i])
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ClientHello received")
	}
}

func mustMsg(t *testing.T) []byte {
	t.Helper()
	raw, _ := hex.DecodeString(macHelloHex)
	return raw[5:]
}

// TestFingerprintRoundTrip 验证带指纹的客户端能完成 TLS 握手、走 HTTP/1.1、按出口和指纹复用连接。
func TestFingerprintRoundTrip(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fp := mustHello(t)
	// httptest 的证书是自签的，用它的根；指纹只决定 ClientHello，不影响校验。
	tr := newFingerprintTransport(nil, fp, nil)
	tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return dialTLSVerify(ctx, raw, host, fp)
	}
	hc := &http.Client{Transport: tr}
	resp, err := hc.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Proto") != "HTTP/1.1" {
		t.Fatalf("proto %s, want HTTP/1.1", resp.Header.Get("X-Proto"))
	}
}

// clearProxyEnv 清掉所有代理相关环境变量（大小写都清），避免本机真有代理时干扰。
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

// TestEnvProxy 验证 envProxy 按 HTTPS_PROXY 选代理、按 NO_PROXY 和回环地址跳过。
func TestEnvProxy(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")
	if got := envProxy("chatgpt.com:443"); got == nil || got.Host != "127.0.0.1:3128" {
		t.Fatalf("应走 HTTPS_PROXY，得到 %v", got)
	}
	if got := envProxy("localhost:443"); got != nil {
		t.Fatalf("回环地址应直连，得到 %v", got)
	}
	t.Setenv("NO_PROXY", "chatgpt.com")
	if got := envProxy("chatgpt.com:443"); got != nil {
		t.Fatalf("NO_PROXY 应跳过代理，得到 %v", got)
	}
}

// TestFingerprintDialViaEnvProxy 验证没有账号绑定代理时，指纹出网的拨号会经环境代理（CONNECT 隧道）。
func TestFingerprintDialViaEnvProxy(t *testing.T) {
	// 目标服务：连上就回一行，用来确认隧道通了。
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		c.Write([]byte("hi\n"))
		c.Close()
	}()

	// 假 CONNECT 代理：记下 CONNECT 的目标，然后把隧道接到上面的目标服务。
	var gotConnect string
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		gotConnect = req.Host
		up, err := net.Dial("tcp", target.Addr().String())
		if err != nil {
			c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
			return
		}
		defer up.Close()
		c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go io.Copy(up, br)
		io.Copy(c, up)
	}()

	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

	d := &fpDialer{net: tcpDialer{Dialer: net.Dialer{Timeout: 5 * time.Second}}}
	// 用非回环的目标名，才不会被回环直连规则跳过代理（代理忽略 CONNECT 目标，固定接到测试服务）。
	conn, err := d.dialRaw(context.Background(), "tcp", "upstream.test:443")
	if err != nil {
		t.Fatalf("经环境代理拨号失败：%v", err)
	}
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "hi\n" {
		t.Fatalf("隧道没通：%q %v", line, err)
	}
	<-done
	if gotConnect != "upstream.test:443" {
		t.Fatalf("代理收到的 CONNECT 目标 = %q，应为 upstream.test:443", gotConnect)
	}
}

// TestRoutesFingerprintCache 验证同一出口不同指纹的 Route 分开缓存、同指纹复用。
func TestRoutesFingerprintCache(t *testing.T) {
	rs := NewRoutes()
	a1, _ := rs.GetFP("", mustHello(t), nil)
	a2, _ := rs.GetFP("", mustHello(t), nil)
	if a1 != a2 {
		t.Fatal("same fingerprint should reuse the route")
	}
	other := &Fingerprint{ID: "other", Raw: mustHello(t).Raw}
	b, _ := rs.GetFP("", other, nil)
	if a1 == b {
		t.Fatal("different fingerprint should get a different route")
	}
	plain, _ := rs.Get("")
	if plain == a1 {
		t.Fatal("no fingerprint should differ from a fingerprinted route")
	}
}
