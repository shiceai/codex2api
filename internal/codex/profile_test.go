package codex

// 画像的离线回归：把每条内置的实抓 ClientHello 喂给 uTLS 的 Fingerprinter 还原成规格，再用 HelloCustom 生成一遍，
// 算出 JA4，和实抓值比对（原始字节、还原后重放都要对上）。不联网。嵌入字节被改坏或截断时这里会先失败。
// JA4 的算法按 FoxIO 的定义就地实现（TCP 上的 TLS），只取算 JA4 要用的字段。

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

func TestProfileFingerprintsJA4(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"http-openssl", fpHTTPOpenSSL.Raw, "t13d301100_1d37bd780c83_8e6e362c5eac"},
		{"http-schannel", fpHTTPSChannel.Raw, "t12d180700_4b22cbed5bed_2dae41c691ec"},
		{"http-securetransport", fpHTTPSecureTransport.Raw, "t12d220700_0d4ca5d4ec72_3304d8368043"},
		{"ws-rustls", fpWSRustls.Raw, "t13d101000_61a7ad8aa9b6_0d308c48d2a3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if len(c.raw) < 6 {
				t.Fatalf("内置 ClientHello 太短：%d 字节", len(c.raw))
			}
			// 原始实抓字节本身的 JA4。
			if got := ja4(c.raw[5:]); got != c.want {
				t.Fatalf("实抓字节 JA4 = %s，应为 %s", got, c.want)
			}
			// 用 uTLS 还原规格再生成一遍，JA4 要一致（证明出网重放能复刻）。
			fpr := &utls.Fingerprinter{AllowBluntMimicry: true}
			spec, err := fpr.FingerprintClientHello(c.raw)
			if err != nil {
				t.Fatalf("还原规格失败：%v", err)
			}
			uc := utls.UClient(nil, &utls.Config{ServerName: "chatgpt.com", InsecureSkipVerify: true}, utls.HelloCustom)
			if err := uc.ApplyPreset(spec); err != nil {
				t.Fatalf("套用规格失败：%v", err)
			}
			if err := uc.BuildHandshakeState(); err != nil {
				t.Fatalf("生成握手失败：%v", err)
			}
			if got := ja4(uc.HandshakeState.Hello.Raw); got != c.want {
				t.Fatalf("还原重放 JA4 = %s，应为 %s", got, c.want)
			}
		})
	}
}

func TestProfilesWellFormed(t *testing.T) {
	if defaultProfile() == nil {
		t.Fatalf("默认画像 %q 不在表里", defaultProfileID)
	}
	seen := map[string]bool{}
	for _, p := range clientProfiles {
		if p.id == "" || p.label == "" || p.osType == "" || p.osVersion == "" || p.arch == "" || p.terminal == "" {
			t.Errorf("画像字段不全：%+v", p)
		}
		if p.httpFP == nil || len(p.httpFP.Raw) == 0 || p.wsFP == nil || len(p.wsFP.Raw) == 0 {
			t.Errorf("画像 %s 缺指纹字节", p.id)
		}
		if seen[p.id] {
			t.Errorf("画像 ID 重复：%s", p.id)
		}
		seen[p.id] = true
		if profilesByID[p.id] != p {
			t.Errorf("profilesByID 没索引到 %s", p.id)
		}
	}
}

func TestAdapterFingerprints(t *testing.T) {
	a := &Adapter{}
	httpFP, wsFP := a.Fingerprints(upstream.Account{})
	if httpFP != defaultProfile().httpFP || wsFP != defaultProfile().wsFP {
		t.Fatalf("Fingerprints 应返回默认画像的指纹")
	}
	if httpFP == nil || wsFP == nil {
		t.Fatalf("默认画像指纹不应为 nil")
	}
}

func TestProfileUserAgent(t *testing.T) {
	p := profilesByID["macos-cli"]
	if got, want := p.userAgent("0.177.1", false), "codex_exec/0.177.1 (Mac OS 15.7.2; arm64) xterm-256color"; got != want {
		t.Errorf("非生成 UA = %q，应为 %q", got, want)
	}
	if got, want := p.userAgent("0.177.1", true), "codex_exec/0.177.1 (Mac OS 15.7.2; arm64) xterm-256color (codex_exec; 0.177.1)"; got != want {
		t.Errorf("生成 UA = %q，应为 %q", got, want)
	}
}

// TestCapturedUserAgent 锁住实抓的 UA：Windows CLI（codex exec）的生成请求 UA 必须逐字节等于 2026-12-11 的实抓
// （见内部文档）。改画像拼法时这里会第一时间拦下。
func TestCapturedUserAgent(t *testing.T) {
	want := "codex_exec/0.177.1 (Windows 10.0.22631; x86_64) xterm-256color (codex_exec; 0.177.1)"
	if got := profilesByID["windows-cli"].userAgent("0.177.1", true); got != want {
		t.Errorf("生成 UA = %q，应为 %q", got, want)
	}
}

// TestClientProfilesUserAgent 核对给管理端的画像列表带生成请求的 UA，版本跟着现在声明的客户端版本。
func TestClientProfilesUserAgent(t *testing.T) {
	a := &Adapter{}
	a.UseVersion("0.177.1")
	ps := a.ClientProfiles()
	if len(ps) != len(clientProfiles) {
		t.Fatalf("画像数 = %d，应为 %d", len(ps), len(clientProfiles))
	}
	want := "codex_exec/0.177.1 (Windows 10.0.22631; x86_64) xterm-256color (codex_exec; 0.177.1)"
	for _, p := range ps {
		if p.ID == "windows-cli" && p.UserAgent != want {
			t.Errorf("windows-cli 的 UA = %q，应为 %q", p.UserAgent, want)
		}
		if p.UserAgent == "" {
			t.Errorf("%s 没带 UA", p.ID)
		}
	}
}

// TestProfileList 核对画像列表：三系统的 CLI，第一个是默认 linux-cli，WebSocket 都用 rustls。
func TestProfileList(t *testing.T) {
	ids := make([]string, len(clientProfiles))
	for i, p := range clientProfiles {
		ids[i] = p.id
		if p.wsFP != fpWSRustls {
			t.Errorf("%s 的 WebSocket 指纹应为 rustls", p.id)
		}
	}
	if got, want := strings.Join(ids, ","), "linux-cli,windows-cli,macos-cli"; got != want {
		t.Fatalf("画像 = %s，应为 %s", got, want)
	}
	if clientProfiles[0].id != defaultProfileID {
		t.Fatalf("第一个画像应是默认 %s", defaultProfileID)
	}
}

// TestProfileResolution 核对按账号覆盖和全局默认的解析。
func TestProfileResolution(t *testing.T) {
	a := &Adapter{}
	if got := a.profileFor(upstream.Account{}).id; got != "linux-cli" {
		t.Errorf("无覆盖应用内置默认 linux-cli，得 %s", got)
	}
	if got := a.profileFor(upstream.Account{Settings: `{"profile":"windows-cli"}`}).id; got != "windows-cli" {
		t.Errorf("覆盖应生效，得 %s", got)
	}
	if got := a.profileFor(upstream.Account{Settings: `{"profile":"nope"}`}).id; got != "linux-cli" {
		t.Errorf("认不出的覆盖应回落默认，得 %s", got)
	}
	if err := a.SetDefaultProfile("macos-cli"); err != nil {
		t.Fatalf("SetDefaultProfile: %v", err)
	}
	if got := a.profileFor(upstream.Account{}).id; got != "macos-cli" {
		t.Errorf("改全局默认后无覆盖应用 macos-cli，得 %s", got)
	}
	if got := a.profileFor(upstream.Account{Settings: `{"profile":"linux-cli"}`}).id; got != "linux-cli" {
		t.Errorf("覆盖应盖过全局默认，得 %s", got)
	}
	if err := a.SetDefaultProfile("nope"); err == nil {
		t.Errorf("未知画像应报错")
	}
}

// TestAccountProfileRoundTrip 核对画像写进／读出账号上游私有设置。
func TestAccountProfileRoundTrip(t *testing.T) {
	a := &Adapter{}
	s, err := a.SetAccountProfile("", "windows-cli")
	if err != nil || s != `{"profile":"windows-cli"}` {
		t.Fatalf("SetAccountProfile: %q %v", s, err)
	}
	if got := a.AccountProfile(s); got != "windows-cli" {
		t.Errorf("AccountProfile = %q，应为 windows-cli", got)
	}
	cleared, err := a.SetAccountProfile(s, "")
	if err != nil || cleared != "" {
		t.Fatalf("清除应得空串：%q %v", cleared, err)
	}
	if a.AccountProfile("") != "" {
		t.Errorf("空设置应读出空画像")
	}
	if _, err := a.SetAccountProfile("", "nope"); err == nil {
		t.Errorf("未知画像应报错")
	}
}

// 以下是算 JA4 要用的最小 ClientHello 解析，照搬抓包工具里的实现（JA3、形状等这里用不上，省掉）。

func isGREASE(v uint16) bool { return v&0x0f0f == 0x0a0a && v>>8 == v&0xff }

func u16list(b []byte) []uint16 {
	var out []uint16
	for i := 0; i+1 < len(b); i += 2 {
		out = append(out, binary.BigEndian.Uint16(b[i:]))
	}
	return out
}

type helloExt struct {
	typ  uint16
	data []byte
}

type clientHello struct {
	legacyVersion uint16
	ciphers       []uint16
	exts          []helloExt
	sni           string
	alpn          []string
	versions      []uint16
	sigAlgs       []uint16
}

func parseClientHello(msg []byte) (*clientHello, error) {
	bad := errors.New("malformed ClientHello")
	if len(msg) < 4 {
		return nil, bad
	}
	b := msg[4:]
	if len(b) < 2+32+1 {
		return nil, bad
	}
	h := &clientHello{legacyVersion: binary.BigEndian.Uint16(b)}
	b = b[34:]
	sidLen := int(b[0])
	if len(b) < 1+sidLen+2 {
		return nil, bad
	}
	b = b[1+sidLen:]
	n := int(binary.BigEndian.Uint16(b))
	if len(b) < 2+n+1 {
		return nil, bad
	}
	for i := 0; i+1 < n; i += 2 {
		h.ciphers = append(h.ciphers, binary.BigEndian.Uint16(b[2+i:]))
	}
	b = b[2+n:]
	cn := int(b[0])
	if len(b) < 1+cn {
		return nil, bad
	}
	b = b[1+cn:]
	if len(b) < 2 {
		return h, nil
	}
	b = b[2:]
	for len(b) >= 4 {
		typ := binary.BigEndian.Uint16(b)
		l := int(binary.BigEndian.Uint16(b[2:]))
		if len(b) < 4+l {
			return nil, bad
		}
		data := b[4 : 4+l]
		h.exts = append(h.exts, helloExt{typ, data})
		switch typ {
		case 0: // server_name
			if len(data) >= 5 {
				sl := int(binary.BigEndian.Uint16(data[3:]))
				if len(data) >= 5+sl {
					h.sni = string(data[5 : 5+sl])
				}
			}
		case 16: // ALPN
			if len(data) >= 2 {
				for p := data[2:]; len(p) > 0 && len(p) >= 1+int(p[0]); p = p[1+int(p[0]):] {
					h.alpn = append(h.alpn, string(p[1:1+int(p[0])]))
				}
			}
		case 43: // supported_versions
			if len(data) >= 1 {
				h.versions = u16list(data[1:])
			}
		case 13: // signature_algorithms
			if len(data) >= 2 {
				h.sigAlgs = u16list(data[2:])
			}
		}
		b = b[4+l:]
	}
	return h, nil
}

func (h *clientHello) extTypes() []uint16 {
	out := make([]uint16, len(h.exts))
	for i, e := range h.exts {
		out[i] = e.typ
	}
	return out
}

func hex4(vs []uint16, skip func(uint16) bool) []string {
	var out []string
	for _, v := range vs {
		if isGREASE(v) || (skip != nil && skip(v)) {
			continue
		}
		out = append(out, fmt.Sprintf("%04x", v))
	}
	return out
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// ja4 算 ClientHello 的 JA4（TCP）。msg 是握手消息（从 0x01 开头，不含 TLS 记录头）。
func ja4(msg []byte) string {
	h, err := parseClientHello(msg)
	if err != nil {
		return "parse-error: " + err.Error()
	}
	ver := h.legacyVersion
	for _, v := range h.versions {
		if !isGREASE(v) && v > ver {
			ver = v
		}
	}
	vs := map[uint16]string{0x0304: "13", 0x0303: "12", 0x0302: "11", 0x0301: "10", 0x0300: "s3"}[ver]
	if vs == "" {
		vs = "00"
	}
	sni := "i"
	if h.sni != "" {
		sni = "d"
	}
	ciphers := hex4(h.ciphers, nil)
	exts := hex4(h.extTypes(), nil)
	alpn := "00"
	if len(h.alpn) > 0 && h.alpn[0] != "" {
		a := h.alpn[0]
		first, last := a[0], a[len(a)-1]
		if isAlnum(first) && isAlnum(last) {
			alpn = string([]byte{first, last})
		} else {
			hx := hex.EncodeToString([]byte(a))
			alpn = string([]byte{hx[0], hx[len(hx)-1]})
		}
	}
	a := fmt.Sprintf("t%s%s%02d%02d%s", vs, sni, min(len(ciphers), 99), min(len(exts), 99), alpn)
	sorted := func(s []string) []string { c := append([]string(nil), s...); sort.Strings(c); return c }
	cb := strings.Join(sorted(ciphers), ",")
	ec := strings.Join(sorted(hex4(h.extTypes(), func(v uint16) bool { return v == 0 || v == 16 })), ",")
	if sa := hex4(h.sigAlgs, nil); len(sa) > 0 {
		ec += "_" + strings.Join(sa, ",")
	}
	hash := func(s string) string {
		if s == "" {
			return "000000000000"
		}
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])[:12]
	}
	return a + "_" + hash(cb) + "_" + hash(ec)
}

// WebSocket 的 rustls 指纹经出口真正拨号时，每条连接都换一个扩展顺序（和官方 rustls 一样），JA4 不变；HTTP 的 OpenSSL
// 指纹顺序固定（OpenSSL 不打乱）。本地监听只收 ClientHello 就断开，握手失败是预期的。
func TestFingerprintOrderPerConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hellos := make(chan []byte, 32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			msg, err := readHello(c)
			c.Close()
			if err == nil {
				hellos <- msg
			}
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	target := "https://localhost:" + port + "/"
	rt, err := outbound.NewRoutes().GetFP("", fpHTTPOpenSSL, fpWSRustls)
	if err != nil {
		t.Fatal(err)
	}
	orders := func(hc *http.Client, want string) int {
		seen := map[string]bool{}
		for range 8 {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if resp, err := hc.Do(req); err == nil {
				resp.Body.Close()
			}
			cancel()
			var msg []byte
			select {
			case msg = <-hellos:
			case <-time.After(3 * time.Second):
				t.Fatal("没收到 ClientHello")
			}
			if got := ja4(msg); got != want {
				t.Fatalf("JA4 = %s，应为 %s", got, want)
			}
			h, err := parseClientHello(msg)
			if err != nil {
				t.Fatal(err)
			}
			seen[fmt.Sprint(h.extTypes())] = true
		}
		return len(seen)
	}
	if n := orders(rt.WS, "t13d101000_61a7ad8aa9b6_0d308c48d2a3"); n < 2 {
		t.Fatalf("WebSocket 的 rustls 握手 8 次应出现不同的扩展顺序，只有 %d 种", n)
	}
	if n := orders(rt.Data, "t13d301100_1d37bd780c83_8e6e362c5eac"); n != 1 {
		t.Fatalf("HTTP 的 OpenSSL 握手扩展顺序应固定，出现了 %d 种", n)
	}
}

// readHello 从连接上读出一条 ClientHello 握手消息（不含记录头，可能跨多条记录）。
func readHello(c net.Conn) ([]byte, error) {
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var msg []byte
	for {
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(c, hdr); err != nil {
			return nil, err
		}
		rec := make([]byte, binary.BigEndian.Uint16(hdr[3:5]))
		if _, err := io.ReadFull(c, rec); err != nil {
			return nil, err
		}
		msg = append(msg, rec...)
		if len(msg) >= 4 {
			if want := 4 + (int(msg[1])<<16 | int(msg[2])<<8 | int(msg[3])); len(msg) >= want {
				return msg[:want], nil
			}
		}
	}
}

// 模型目录请求带实抓的 accept、accept-encoding（顺序经出口时按 modelsHeaderOrder 写）；上游回 zstd 压缩的目录也能解。
func TestModelsRequestShape(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, now)
	models, tag, err := a.fetchModels(context.Background(), hc, &credential{AccessToken: "at", AccountID: "acct"}, defaultProfile())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) == 0 || tag == "" {
		t.Fatalf("目录没解出来：%v %q", models, tag)
	}
	h := f.lastHeader
	for k, want := range map[string]string{"Accept": "*/*", "Accept-Encoding": "zstd,gzip", "Originator": clientOriginator,
		"Version": baseClientVersion, "Chatgpt-Account-Id": "acct"} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q，应为 %q", k, got, want)
		}
	}
	want := "version,authorization,chatgpt-account-id,originator,user-agent,accept,accept-encoding,host"
	if got := strings.Join(modelsHeaderOrder, ","); got != want {
		t.Fatalf("模型目录请求头顺序 = %s，应为实抓的 %s", got, want)
	}
	// 额度请求：accept 同样是 */*，不带 originator 和版本（实抓）。
	if _, err := a.fetchUsage(context.Background(), hc, &credential{AccessToken: "at", AccountID: "acct"}, defaultProfile()); err != nil {
		t.Fatal(err)
	}
	if h := f.lastHeader; h.Get("Accept") != "*/*" || h.Get("Accept-Encoding") != "zstd,gzip" || h.Get("Originator") != "" || h.Get("Version") != "" {
		t.Fatalf("额度请求头不对：%v", h)
	}
}

// WebSocket 握手请求头的写出顺序和写法照实抓；实抓里没有的转发头按名字排在 sec-websocket-extensions 前。
func TestWSHeaderNames(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"Sec-WebSocket-Extensions", "X-Openai-Subagent", "Cookie", "Chatgpt-Account-Id", "Authorization",
		"User-Agent", "Originator", "Version", "X-Codex-Exclude-Stream-Fields", "X-Codex-Exclude", "X-Codex-Beta-Features",
		"X-Client-Request-Id", "Session-Id", "Thread-Id", "X-Codex-Window-Id", "X-Codex-Turn-Metadata", "X-Codex-Routing-Hint",
		"OpenAI-Beta", "X-Codex-Installation-Id", "X-Openai-Memgen-Request"} {
		h.Set(k, "v")
	}
	want := "Host,Connection,Upgrade,Sec-WebSocket-Version,Sec-WebSocket-Key,cookie,chatgpt-account-id,authorization," +
		"user-agent,originator,version,x-codex-exclude-stream-fields,x-codex-exclude,x-codex-beta-features,x-client-request-id," +
		"session-id,thread-id,x-codex-window-id,x-codex-turn-metadata,x-codex-routing-hint,openai-beta,x-codex-installation-id," +
		"x-openai-memgen-request,x-openai-subagent,sec-websocket-extensions"
	if got := strings.Join(wsHeaderNames(h), ","); got != want {
		t.Fatalf("握手头顺序 =\n%s\n应为\n%s", got, want)
	}
}

// 令牌刷新和登录换令牌的请求形态照实抓（2026-12-12，CLI 0.177.1）：刷新是紧凑 JSON、带 refresh_reason 和客户端身份头、
// 不带令牌和账号头；换令牌是按原始字段顺序的表单，不带客户端身份头。头的顺序经出口时按各自的表写。
func TestTokenRequestShapes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{rt: "rt-1", authCode: "code-1", authVerifier: "verifier-1"}
	f.newAccess = accessToken(t, now.Add(10*24*time.Hour), "plus")
	a, hc := newTestAdapter(t, f, now)
	ctx := context.Background()

	// 快过期：主动刷新。
	expiring := &credential{AccessToken: accessToken(t, now.Add(time.Minute), "plus"), RefreshToken: "rt-1", AccountID: "acct-1"}
	if _, err := a.Token(ctx, hc, upstream.Account{ID: 1, Credential: expiring.encode()}, false); err != nil {
		t.Fatal(err)
	}
	want := `{"client_id":"` + oauthClientID + `","grant_type":"refresh_token","refresh_reason":"proactive_expiry","refresh_token":"rt-1"}`
	if f.tokenBody != want {
		t.Fatalf("刷新请求体 =\n%s\n应为\n%s", f.tokenBody, want)
	}
	h := f.tokenHeader
	for k, v := range map[string]string{"Content-Type": "application/json", "Originator": clientOriginator, "Accept": "*/*",
		"Accept-Encoding": "zstd,gzip", "User-Agent": defaultProfile().userAgent(baseClientVersion, false),
		"Authorization": "", "Chatgpt-Account-Id": ""} {
		if got := h.Get(k); got != v {
			t.Errorf("刷新请求头 %s = %q，应为 %q", k, got, v)
		}
	}
	// 上游拒绝了令牌：强制刷新。
	fresh := &credential{AccessToken: accessToken(t, now.Add(time.Hour), "plus"), RefreshToken: "rt-new", AccountID: "acct-1"}
	if _, err := a.Token(ctx, hc, upstream.Account{ID: 1, Credential: fresh.encode()}, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.tokenBody, `"refresh_reason":"unauthorized_recovery"`) {
		t.Fatalf("强制刷新的原因不对：%s", f.tokenBody)
	}

	if _, err := a.Exchange(ctx, hc, "code-1", "verifier-1", "", ""); err != nil {
		t.Fatal(err)
	}
	wantForm := "grant_type=authorization_code&client_id=" + oauthClientID + "&code=code-1" +
		"&redirect_uri=http%3A%2F%2F127.0.0.1%3A1455%2Fauth%2Fcallback&code_verifier=verifier-1"
	if f.tokenBody != wantForm {
		t.Fatalf("换令牌表单 =\n%s\n应为\n%s", f.tokenBody, wantForm)
	}
	if h := f.tokenHeader; h.Get("Accept") != "*/*" || h.Get("Accept-Encoding") != "zstd,gzip" || h.Get("Originator") != "" {
		t.Fatalf("换令牌请求头不对：%v", h)
	}

	for name, c := range map[string]struct {
		got  []string
		want string
	}{
		"刷新":       {refreshHeaderOrder, "content-type,originator,user-agent,accept,accept-encoding,host,content-length"},
		"换令牌":      {exchangeHeaderOrder, "content-type,accept,accept-encoding,host,content-length"},
		"额度":       {usageHeaderOrder, "user-agent,authorization,chatgpt-account-id,accept,accept-encoding,host"},
		"查 PAT 身份": {whoamiHeaderOrder, "authorization,originator,user-agent,accept,accept-encoding,host"},
	} {
		if got := strings.Join(c.got, ","); got != c.want {
			t.Errorf("%s请求头顺序 = %s，应为实抓的 %s", name, got, c.want)
		}
	}
}
