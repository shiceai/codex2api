package outbound

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"

	utls "github.com/refraction-networking/utls"
)

// capturedRustlsOrders 是官方 CLI 0.177.1 的四条实抓 rustls 握手（WebSocket：Windows 两轮、Linux 一轮，加改了
// originator 的一轮）的扩展顺序，各不相同。每条都要能由某个种子排出来，证明哈希和排序照搬对了：10 个扩展有 362 万种
// 顺序，6.5 万个种子碰巧排出一条的机会不到 2%，四条都碰巧的机会约千万分之一。
var capturedRustlsOrders = [][]uint16{
	{0x002b, 0x000d, 0x0000, 0x0017, 0x000a, 0x0033, 0x000b, 0x0005, 0x002d, 0x0023},
	{0x002d, 0x0033, 0x0000, 0x000b, 0x000d, 0x0005, 0x002b, 0x0017, 0x0023, 0x000a},
	{0x0023, 0x000b, 0x0000, 0x002b, 0x0005, 0x0033, 0x0017, 0x000a, 0x002d, 0x000d},
	{0x000a, 0x002b, 0x0005, 0x000d, 0x0017, 0x0033, 0x000b, 0x0023, 0x002d, 0x0000},
}

// fakeHello 拼一个 ClientHello（含记录头），扩展按 types 的顺序，每个扩展的内容是两字节的类型，便于核对内容跟着类型走。
func fakeHello(types []uint16) []byte {
	var exts []byte
	for _, typ := range types {
		exts = binary.BigEndian.AppendUint16(exts, typ)
		exts = binary.BigEndian.AppendUint16(exts, 2)
		exts = binary.BigEndian.AppendUint16(exts, typ)
	}
	body := []byte{0x03, 0x03}
	body = append(body, make([]byte, 32)...)    // 随机数
	body = append(body, 0)                      // 会话 ID
	body = append(body, 0x00, 0x02, 0x13, 0x01) // 一个加密套件
	body = append(body, 0x01, 0x00)             // 压缩
	body = binary.BigEndian.AppendUint16(body, uint16(len(exts)))
	body = append(body, exts...)
	return withRecordHeader(append([]byte{0x01, 0, byte(len(body) >> 8), byte(len(body))}, body...))
}

// withRecordHeader 给握手消息加上 5 字节的 TLS 记录头。
func withRecordHeader(msg []byte) []byte {
	return append([]byte{0x16, 0x03, 0x01, byte(len(msg) >> 8), byte(len(msg))}, msg...)
}

// extTypes 按顺序取出 raw（含记录头）里的扩展类型；pairs 为 true 时同时核对每个扩展的内容是 fakeHello 写的类型。
func extTypes(t *testing.T, raw []byte, pairs bool) []uint16 {
	t.Helper()
	p, ok := extensionsStart(raw)
	if !ok {
		t.Fatalf("解析不了 ClientHello")
	}
	var out []uint16
	for p < len(raw) {
		typ := binary.BigEndian.Uint16(raw[p:])
		n := int(binary.BigEndian.Uint16(raw[p+2:]))
		if pairs && (n != 2 || binary.BigEndian.Uint16(raw[p+4:]) != typ) {
			t.Fatalf("扩展 0x%04x 的内容没跟着走", typ)
		}
		out = append(out, typ)
		p += 4 + n
	}
	return out
}

func TestRustlsOrderMatchesCaptures(t *testing.T) {
	for i, want := range capturedRustlsOrders {
		raw := fakeHello(want)
		var seeds []int
		for s := range 1 << 16 {
			if slices.Equal(extTypes(t, reordered(t, raw, uint16(s)), false), want) {
				seeds = append(seeds, s)
			}
		}
		if len(seeds) == 0 {
			t.Errorf("第 %d 条实抓顺序没有种子能排出来", i+1)
		} else {
			t.Logf("第 %d 条实抓顺序的种子：%v", i+1, seeds)
		}
	}
}

// 重排只换顺序：长度、扩展之前的字节、每个扩展的内容都不变；PSK 留在最后；解析不了的报告失败。
func TestRustlsReorderKeepsContent(t *testing.T) {
	types := []uint16{0x0000, 0x000a, 41, 0x000d, 0x002b, 0x0033}
	raw := fakeHello(types)
	start, _ := extensionsStart(raw)
	orders := map[string]bool{}
	for s := range 64 {
		out := reordered(t, raw, uint16(s))
		if len(out) != len(raw) || !bytes.Equal(out[:start], raw[:start]) {
			t.Fatalf("种子 %d：扩展之前的字节或长度变了", s)
		}
		got := extTypes(t, out, true)
		if got[len(got)-1] != 41 {
			t.Fatalf("种子 %d：PSK 应在最后：%x", s, got)
		}
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		want := slices.Clone(types)
		slices.Sort(want)
		if !slices.Equal(sorted, want) {
			t.Fatalf("种子 %d：扩展集合变了：%x", s, got)
		}
		orders[hex.EncodeToString(out[start:])] = true
	}
	if len(orders) < 10 {
		t.Fatalf("64 个种子只排出 %d 种顺序", len(orders))
	}
	if _, ok := rustlsReorder([]byte{0x16, 0x03, 0x01, 0x00, 0x01, 0x01}, 1); ok {
		t.Fatalf("解析不了的应报告失败")
	}
	if _, ok := rustlsReorder(raw[:len(raw)-1], 1); ok {
		t.Fatalf("长度对不上的应报告失败")
	}
	if _, err := (&Fingerprint{ID: "bad", Raw: raw[:len(raw)-1], RustlsOrder: true}).spec(); err == nil {
		t.Fatalf("重排失败时 spec 应报错，不能悄悄用固定顺序")
	}
}

// 打开 RustlsOrder 后每次还原出的握手扩展顺序会变；不打开时固定。
func TestFingerprintRustlsOrderVaries(t *testing.T) {
	raw, _ := hex.DecodeString(macHelloHex)
	orders := func(fp *Fingerprint) int {
		seen := map[string]bool{}
		for range 20 {
			s, err := fp.spec()
			if err != nil {
				t.Fatal(err)
			}
			uc := utls.UClient(nil, &utls.Config{ServerName: "chatgpt.com"}, utls.HelloCustom)
			if err := uc.ApplyPreset(s); err != nil {
				t.Fatal(err)
			}
			if err := uc.BuildHandshakeState(); err != nil {
				t.Fatal(err)
			}
			seen[fmtTypes(extTypes(t, withRecordHeader(uc.HandshakeState.Hello.Raw), false))] = true
		}
		return len(seen)
	}
	if n := orders(&Fingerprint{ID: "fixed", Raw: raw}); n != 1 {
		t.Fatalf("没打开重排时顺序应固定，出现了 %d 种", n)
	}
	if n := orders(&Fingerprint{ID: "rustls", Raw: raw, RustlsOrder: true}); n < 2 {
		t.Fatalf("打开重排后 20 次握手应出现不同的顺序，只有 %d 种", n)
	}
}

func reordered(t *testing.T, raw []byte, seed uint16) []byte {
	t.Helper()
	out, ok := rustlsReorder(raw, seed)
	if !ok {
		t.Fatalf("重排失败")
	}
	return out
}

func fmtTypes(types []uint16) string {
	var b []byte
	for _, typ := range types {
		b = binary.BigEndian.AppendUint16(b, typ)
	}
	return hex.EncodeToString(b)
}
