package clientshape

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestUserAgent(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"codex_exec/0.177.1 (Debian 12.0.0; x86_64) unknown", "codex_exec/{version} ({os}; {arch}) {terminal}"},
		{"codex_exec/0.177.1 (Windows 10.0.22631; x86_64) xterm-256color (codex_exec; 0.177.1)",
			"codex_exec/{version} ({os}; {arch}) {terminal} (codex_exec; {version})"},
		// 认不出格式：只换版本号。
		{"something 0.177.1 else", "something {version} else"},
	} {
		if got := UserAgent(c.in, "0.177.1"); got != c.want {
			t.Errorf("UserAgent(%q) = %q，应为 %q", c.in, got, c.want)
		}
	}
	if got := WithoutGenSuffix("codex_exec/{version} ({os}; {arch}) {terminal} (codex_exec; {version})"); got != "codex_exec/{version} ({os}; {arch}) {terminal}" {
		t.Errorf("WithoutGenSuffix = %q", got)
	}
}

func TestHeaders(t *testing.T) {
	got := Headers([][2]string{
		{"Host", "chatgpt.com"}, {"authorization", "Bearer x"}, {"version", "0.177.1"},
		{"user-agent", "codex_exec/0.177.1 (Debian 12.0.0; x86_64) unknown"}, {"Sec-WebSocket-Key", "abc"}, {"accept", "*/*"},
	}, "0.177.1")
	want := []Header{{"Host", "chatgpt.com"}, {"authorization", Varies}, {"version", VersionMark},
		{"user-agent", "codex_exec/{version} ({os}; {arch}) {terminal}"}, {"Sec-WebSocket-Key", Varies}, {"accept", "*/*"}}
	if !slices.Equal(got, want) {
		t.Fatalf("Headers =\n%v\n应为\n%v", got, want)
	}
}

func TestBodyFields(t *testing.T) {
	got, err := BodyFields([]byte(`{"model":"m","stream":true,"reasoning":{"effort":"low","context":"x"},"input":[{"a":1}],"client_metadata":{"z":"1","a":"2"}}`))
	if err != nil {
		t.Fatal(err)
	}
	// 顶层按出现顺序，里层按名字排；数组不展开。
	want := "model,stream,reasoning,reasoning.context,reasoning.effort,input,client_metadata,client_metadata.a,client_metadata.z"
	if strings.Join(got, ",") != want {
		t.Fatalf("BodyFields = %v", got)
	}
	if _, err := BodyFields([]byte(`[1]`)); err == nil {
		t.Fatal("不是对象应报错")
	}
}

func TestZstdFrame(t *testing.T) {
	// CLI 的帧头：不写原始长度、不是单段、窗口 2 MiB。
	if got, err := ZstdFrame([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x58, 1, 2, 3}); err != nil || got != "28b52ffd0058" {
		t.Fatalf("ZstdFrame = %q %v", got, err)
	}
	// 单段、带 1 字节原始长度：长度记成标记。
	if got, err := ZstdFrame([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x20, 0x07, 1}); err != nil || got != "28b52ffd20<fcs>" {
		t.Fatalf("ZstdFrame single = %q %v", got, err)
	}
	if _, err := ZstdFrame([]byte("{}")); err == nil {
		t.Fatal("不是 zstd 应报错")
	}
}

// buildHello 拼一条 ClientHello 握手消息：随机数、会话 ID、密钥随机，扩展按 order 的顺序。
func buildHello(order []uint16) []byte {
	ext := map[uint16][]byte{
		0:  append([]byte{0, 14, 0, 0, 11}, "chatgpt.com"...),
		10: {0, 4, 0x11, 0xec, 0x00, 0x1d},
		43: {2, 3, 4},
		13: {0, 2, 4, 3},
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	ext[51] = append([]byte{0, 36, 0x00, 0x1d, 0, 32}, key...)
	var exts []byte
	for _, typ := range order {
		exts = binary.BigEndian.AppendUint16(exts, typ)
		exts = binary.BigEndian.AppendUint16(exts, uint16(len(ext[typ])))
		exts = append(exts, ext[typ]...)
	}
	body := []byte{3, 3}
	random := make([]byte, 32+32)
	_, _ = rand.Read(random)
	body = append(body, random[:32]...)
	body = append(body, 32)
	body = append(body, random[32:]...)
	body = append(body, 0, 4, 0x13, 0x01, 0x13, 0x02, 1, 0)
	body = binary.BigEndian.AppendUint16(body, uint16(len(exts)))
	body = append(body, exts...)
	return append([]byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
}

func TestNormalizeHello(t *testing.T) {
	a := buildHello([]uint16{0, 10, 13, 43, 51})
	b := buildHello([]uint16{51, 43, 0, 13, 10})
	na, err := Normalize(a, true)
	if err != nil {
		t.Fatal(err)
	}
	nb, err := Normalize(b, true)
	if err != nil {
		t.Fatal(err)
	}
	fa := Shape{TLS: map[string]Hello{"x": na}}.Format()
	if fb := (Shape{TLS: map[string]Hello{"x": nb}}).Format(); !bytes.Equal(fa, fb) {
		t.Fatalf("随机数、密钥、扩展顺序不同的同一个客户端，归一后应相同：\n%s\n%s", fa, fb)
	}
	if !strings.Contains(string(fa), `"shares=001d/32"`) || na.SessionID != 32 || na.JA4 == "" {
		t.Fatalf("归一结果不对：%s", fa)
	}
	// 不打乱时顺序要比。
	oa, _ := Normalize(a, false)
	ob, _ := Normalize(b, false)
	if bytes.Equal(Shape{TLS: map[string]Hello{"x": oa}}.Format(), Shape{TLS: map[string]Hello{"x": ob}}.Format()) {
		t.Fatal("扩展顺序不同时不应相同")
	}
	order, err := ExtensionOrder(b)
	if err != nil || !slices.Equal(order, []uint16{51, 43, 0, 13, 10}) {
		t.Fatalf("ExtensionOrder = %v %v", order, err)
	}
	// 带记录头的拆开。
	rec := append([]byte{0x16, 3, 1, byte(len(a) >> 8), byte(len(a))}, a...)
	if msg, err := Records(rec); err != nil || !bytes.Equal(msg, a) {
		t.Fatalf("Records: %v", err)
	}
	if _, err := Records(rec[:len(rec)-1]); err == nil {
		t.Fatal("截断的记录应报错")
	}
}

func TestShapeIDAndParse(t *testing.T) {
	s := Shape{TLS: map[string]Hello{"http": {JA4: "x"}}, Requests: map[string]Request{"models": {Method: "GET", Headers: []Header{{"a", "b"}}}}}
	p, err := Parse(s.Format())
	if err != nil || !p.Equal(s) || p.ID() != s.ID() || len(s.ID()) != 12 {
		t.Fatalf("Parse: %v", err)
	}
	// 摘要和写法无关。
	compact := strings.Join(strings.Fields(string(s.Format())), "")
	if c, err := Parse([]byte(compact)); err != nil || c.ID() != s.ID() {
		t.Fatalf("compact: %v", err)
	}
	s.Requests["models"].Headers[0].Value = "c"
	if s.ID() == p.ID() {
		t.Fatal("内容变了摘要应变")
	}
	if _, err := Parse([]byte(`{"tls":{"http":{}},"requests":{"m":{}},"extra":1}`)); err == nil {
		t.Fatal("不认识的字段应报错")
	}
}

func TestVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.176.0", "0.175.0", true},
		{"0.175.1", "0.175.0", true},
		{"1.0.0", "0.999.999", true},
		{"0.175.0", "0.175.0", false},
		{"0.174.9", "0.175.0", false},
		{"0.180.0-beta", "0.175.0", false},
		{"0.180.0", "bad", true},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
	for _, v := range []string{"", "1.2", "0.0177.0", "0.1000.0", "1.2.3+x", "a.b.c"} {
		if _, ok := ParseVersion(v); ok {
			t.Errorf("ParseVersion(%q) 应不认", v)
		}
	}
}

// releaseDoc 是 npm 的版本文档：各平台包都指向 version。
func releaseDoc(name, version string) map[string]any {
	opt := map[string]string{}
	for _, p := range ReleasePlatforms {
		opt[Package+"-"+p] = "npm:" + Package + "@" + version + "-" + p
	}
	return map[string]any{"name": name, "version": version, "optionalDependencies": opt}
}

func TestParseRelease(t *testing.T) {
	enc := func(doc map[string]any) []byte {
		b, _ := json.Marshal(doc)
		return b
	}
	if v, err := ParseRelease(enc(releaseDoc(Package, "0.176.0"))); err != nil || v != "0.176.0" {
		t.Fatalf("valid: %q %v", v, err)
	}
	mismatch := releaseDoc(Package, "0.176.0")
	mismatch["optionalDependencies"].(map[string]string)[Package+"-linux-x64"] = "npm:" + Package + "@0.175.0-linux-x64"
	missing := releaseDoc(Package, "0.176.0")
	delete(missing["optionalDependencies"].(map[string]string), Package+"-win32-arm64")
	for name, raw := range map[string][]byte{
		"other package":    enc(releaseDoc(Package+"-sdk", "0.176.0")),
		"prerelease":       enc(releaseDoc(Package, "0.177.0-alpha.1")),
		"build metadata":   enc(releaseDoc(Package, "0.177.0+abc")),
		"leading zero":     enc(releaseDoc(Package, "0.0177.0")),
		"part over 999":    enc(releaseDoc(Package, "0.1000.0")),
		"two parts":        enc(releaseDoc(Package, "1.2")),
		"platform differs": enc(mismatch),
		"platform missing": enc(missing),
		"not json":         []byte("<html>"),
	} {
		if v, err := ParseRelease(raw); err == nil {
			t.Errorf("%s: accepted %q", name, v)
		}
	}
}

func TestTable(t *testing.T) {
	const id = "1a84883cf862"
	tb, err := ParseTable([]byte(`{"versions":[{"version":"0.177.1","shape":"` + id + `"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !tb.Add("0.177.4", id, 2) || !tb.Add("0.177.3", "000000000000", 2) || tb.Add("0.177.4", id, 2) {
		t.Fatal("Add 的返回不对")
	}
	// 从新到旧排，只留 2 条。
	if len(tb.Versions) != 2 || tb.Versions[0].Version != "0.177.4" || tb.Versions[1].Version != "0.177.3" {
		t.Fatalf("Add 后 = %v", tb.Versions)
	}
	if tb.Newest(id) != "0.177.4" || tb.Newest("000000000000") != "0.177.3" || tb.Newest("ffffffffffff") != "" {
		t.Fatalf("Newest 不对")
	}
	if !tb.Has("0.177.4", id) || tb.Has("0.177.4", "000000000000") {
		t.Fatal("Has 不对")
	}
	if p, err := ParseTable(tb.Format()); err != nil || len(p.Versions) != 2 {
		t.Fatalf("round trip: %v", err)
	}
	for name, raw := range map[string]string{
		"empty":      `{"versions":[]}`,
		"bad shape":  `{"versions":[{"version":"0.1.0","shape":"XYZ"}]}`,
		"prerelease": `{"versions":[{"version":"0.1.0-a","shape":"` + id + `"}]}`,
		"duplicate":  `{"versions":[{"version":"0.1.0","shape":"` + id + `"},{"version":"0.1.0","shape":"` + id + `"}]}`,
		"unknown":    `{"versions":[{"version":"0.1.0","shape":"` + id + `","x":1}]}`,
		"too big":    `{"versions":[{"version":"0.1.0","shape":"` + id + `"}],"pad":"` + strings.Repeat("x", TableBytes) + `"}`,
	} {
		if _, err := ParseTable([]byte(raw)); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}
