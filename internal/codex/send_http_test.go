package codex

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestOrderedGenHeaders(t *testing.T) {
	h := http.Header{}
	for k, v := range map[string]string{
		"Authorization": "Bearer x", "Chatgpt-Account-Id": "acct", "Originator": "codex_exec",
		"Version": "1.0.0", "User-Agent": "ua", "Accept": "text/event-stream", "Content-Type": "application/json",
		"Content-Encoding": "zstd", "Accept-Encoding": "zstd,gzip", "X-Codex-Routing-Hint": "model=gpt",
		"X-Codex-Installation-Id": "inst", "X-Client-Request-Id": "rid", "Session-Id": "sid", "Thread-Id": "tid",
		"X-Codex-Window-Id": "sid:0", "X-Codex-Turn-Metadata": "{}", "X-Codex-Beta-Features": "remote_compaction_v2",
		"X-Codex-Exclude": "tools", "X-Codex-Exclude-Stream-Fields": "delta",
		"X-Openai-Internal-Codex-Responses-Lite": "true", "Cookie": "c=1", "X-Openai-Subagent": "review",
	} {
		h.Set(k, v)
	}
	got := orderedGenHeaders(h, "chatgpt.com", 42)
	want := []string{
		"version", "x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features", "x-codex-window-id",
		"x-codex-turn-metadata", "x-openai-internal-codex-responses-lite", "x-codex-routing-hint",
		"x-codex-installation-id", "x-client-request-id", "session-id", "thread-id", "accept", "content-encoding",
		"content-type", "authorization", "chatgpt-account-id", "originator", "user-agent", "accept-encoding",
		"cookie", "x-openai-subagent", "host", "content-length",
	}
	if len(got) != len(want) {
		t.Fatalf("头数量 %d，应为 %d：%+v", len(got), len(want), got)
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("第 %d 个头是 %q，应为 %q\n全部：%+v", i, got[i].Name, name, got)
		}
	}
	last := got[len(got)-2:]
	if last[0].Name != "host" || last[0].Value != "chatgpt.com" || last[1].Name != "content-length" || last[1].Value != "42" {
		t.Fatalf("结尾应是 host、content-length：%+v", last)
	}

	// 关了 WebSocket 时 Send 去掉 version，其余顺序不变。
	h.Del("Version")
	if got := orderedGenHeaders(h, "chatgpt.com", 42); got[0].Name != "x-codex-exclude-stream-fields" || len(got) != len(want)-1 {
		t.Fatalf("不带 version 时：%+v", got)
	}
}

func TestDecodeBody(t *testing.T) {
	// identity：原样返回同一个 ReadCloser。
	orig := io.NopCloser(strings.NewReader("plain"))
	rc, err := decodeBody("", orig)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "plain" {
		t.Fatalf("identity body=%q", b)
	}

	// gzip。
	var gzbuf bytes.Buffer
	gw := gzip.NewWriter(&gzbuf)
	gw.Write([]byte("hello-gzip"))
	gw.Close()
	tc := &trackClose{Reader: bytes.NewReader(gzbuf.Bytes())}
	rc, err = decodeBody("gzip", tc)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "hello-gzip" {
		t.Fatalf("gzip body=%q", b)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !tc.closed {
		t.Fatalf("关闭解压流应连同关闭底层响应体")
	}

	// zstd。
	enc, _ := zstd.NewWriter(nil)
	zb := enc.EncodeAll([]byte("hello-zstd"), nil)
	tc2 := &trackClose{Reader: bytes.NewReader(zb)}
	rc, err = decodeBody("zstd", tc2)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "hello-zstd" {
		t.Fatalf("zstd body=%q", b)
	}
	rc.Close()
	if !tc2.closed {
		t.Fatalf("关闭 zstd 解压流应连同关闭底层响应体")
	}
}

type trackClose struct {
	io.Reader
	closed bool
}

func (t *trackClose) Close() error { t.closed = true; return nil }

// TestCompressFrame 核对请求体的 zstd 帧照实抓：帧头和官方 CLI 相同（不写原始长度、不带校验和、窗口 2 MiB），128 KB 一块，
// 换了帧头仍能解开；超过窗口的重复内容也不引用到窗口以外。
func TestCompressFrame(t *testing.T) {
	random := func(n int, seed byte) []byte {
		b := make([]byte, n)
		x := uint32(seed) + 1
		for i := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[i] = byte(x)
		}
		return b
	}
	far := random(2<<20+300_000, 7)
	cases := map[string]struct {
		src    []byte
		blocks int
	}{
		"tiny":     {[]byte(`{"input":"hi"}`), 1},
		"request":  {[]byte(strings.Repeat(`{"type":"message","role":"user","content":"hello"},`, 1200)), 1},
		"multi":    {append(random(150_000, 1), random(150_000, 1)...), 3},
		"far-copy": {append(far, far...), (2*len(far) + 128<<10 - 1) / (128 << 10)},
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxWindow(zstdWindow))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	for name, c := range cases {
		out, err := compress(c.src)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.HasPrefix(out, zstdFrameHeader) {
			t.Errorf("%s: 帧头 = % x，应为 % x", name, out[:8], zstdFrameHeader)
		}
		var h zstd.Header
		if err := h.Decode(out); err != nil || h.HasFCS || h.SingleSegment || h.HasCheckSum || h.WindowSize != zstdWindow {
			t.Errorf("%s: 帧头不对：%+v %v", name, h, err)
		}
		blocks, p := 0, len(zstdFrameHeader)
		for p+3 <= len(out) {
			bh := uint32(out[p]) | uint32(out[p+1])<<8 | uint32(out[p+2])<<16
			blocks++
			p += 3
			if (bh>>1)&3 == 1 {
				p++
			} else {
				p += int(bh >> 3)
			}
			if bh&1 != 0 {
				break
			}
		}
		if blocks != c.blocks || p != len(out) {
			t.Errorf("%s: %d 块、结束于 %d/%d，应为 %d 块到末尾", name, blocks, p, len(out), c.blocks)
		}
		got, err := dec.DecodeAll(out, nil)
		if err != nil || !bytes.Equal(got, c.src) {
			t.Errorf("%s: 解不开或内容不同：%v", name, err)
		}
	}
}
