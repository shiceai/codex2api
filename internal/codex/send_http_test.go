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
		"Authorization": "Bearer x", "Chatgpt-Account-Id": "acct", "Originator": "codex_cli_rs",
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
		"x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features", "x-codex-window-id",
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
	for _, g := range got {
		if g.Name == "version" {
			t.Fatalf("HTTP 生成请求不应带 version")
		}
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
