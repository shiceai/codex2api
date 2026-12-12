package codex

// 画像的离线回归：把每条内置的实抓 ClientHello 喂给 uTLS 的 Fingerprinter 还原成规格，再用 HelloCustom 生成一遍，
// 算出 JA4，和实抓值比对（原始字节、还原后重放都要对上）。不联网。嵌入字节被改坏或截断时这里会先失败。
// JA4 的算法按 FoxIO 的定义就地实现（TCP 上的 TLS），只取算 JA4 要用的字段。

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	utls "github.com/refraction-networking/utls"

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
		if p.id == "" || p.label == "" || p.originator == "" || p.osType == "" || p.osVersion == "" || p.arch == "" || p.terminal == "" {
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

// TestCapturedUserAgents 锁住实抓的 UA：Windows CLI（codex exec）和 Windows VS Code 的生成请求 UA 必须逐字节等于
// 2026-12-11 的实抓（见内部文档），后缀都是 (codex_exec; 版本)。改画像拼法时这里会第一时间拦下。
func TestCapturedUserAgents(t *testing.T) {
	cases := []struct{ id, want string }{
		{"windows-cli", "codex_exec/0.177.1 (Windows 10.0.22631; x86_64) xterm-256color (codex_exec; 0.177.1)"},
		{"windows-vscode", "codex_vscode/0.177.1 (Windows 10.0.22631; x86_64) xterm-256color (codex_exec; 0.177.1)"},
	}
	for _, c := range cases {
		p := profilesByID[c.id]
		if p == nil {
			t.Fatalf("缺画像 %s", c.id)
		}
		if got := p.userAgent("0.177.1", true); got != c.want {
			t.Errorf("%s 生成 UA = %q，应为 %q", c.id, got, c.want)
		}
	}
}

// TestProfileMatrix 核对画像全集：系统 × 身份共 9 个，默认是 linux-cli，captured 标记符合实抓情况。
func TestProfileMatrix(t *testing.T) {
	if len(clientProfiles) != 9 {
		t.Fatalf("画像应有 9 个，实际 %d", len(clientProfiles))
	}
	if clientProfiles[0].id != defaultProfileID || defaultProfileID != "linux-cli" {
		t.Fatalf("默认画像应为 linux-cli，第一个是 %s", clientProfiles[0].id)
	}
	captured := map[string]bool{
		"linux-cli": true, "windows-cli": true, "macos-cli": true, "windows-vscode": true,
	}
	for _, p := range clientProfiles {
		if p.httpFP == nil || p.wsFP == nil || p.wsFP != fpWSRustls {
			t.Errorf("%s 指纹不对：http=%v ws=%v", p.id, p.httpFP, p.wsFP)
		}
		if p.captured != captured[p.id] {
			t.Errorf("%s captured = %v，应为 %v", p.id, p.captured, captured[p.id])
		}
	}
}

// TestProfileResolution 核对按账号覆盖和全局默认的解析。
func TestProfileResolution(t *testing.T) {
	a := &Adapter{}
	if got := a.profileFor(upstream.Account{}).id; got != "linux-cli" {
		t.Errorf("无覆盖应用内置默认 linux-cli，得 %s", got)
	}
	if got := a.profileFor(upstream.Account{Settings: `{"profile":"windows-vscode"}`}).id; got != "windows-vscode" {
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
