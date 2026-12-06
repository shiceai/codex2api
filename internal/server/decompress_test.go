package server

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func compressBody(t *testing.T, enc string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	switch enc {
	case "gzip":
		w := gzip.NewWriter(&buf)
		_, _ = w.Write(data)
		_ = w.Close()
	case "deflate":
		w := zlib.NewWriter(&buf)
		_, _ = w.Write(data)
		_ = w.Close()
	case "zstd":
		w, _ := zstd.NewWriter(&buf)
		_, _ = w.Write(data)
		_ = w.Close()
	}
	return buf.Bytes()
}

// 三种编码都能解开；不支持的、叠加的、损坏的回错误；解压后超过上限回 errBodyTooLarge。
func TestDecodeBody(t *testing.T) {
	data := []byte(`{"model":"m","input":"` + strings.Repeat("hi ", 100) + `"}`)
	for _, enc := range []string{"gzip", "deflate", "zstd", "GZIP"} {
		got, err := decodeBody([]string{enc}, compressBody(t, strings.ToLower(enc), data), 1<<20)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %v %q", enc, err, got)
		}
	}
	if got, err := decodeBody(nil, data, 1<<20); err != nil || !bytes.Equal(got, data) {
		t.Fatal("identity")
	}
	for name, encs := range map[string][]string{"br": {"br"}, "stacked": {"gzip, zstd"}, "repeated": {"gzip", "gzip"}} {
		if _, err := decodeBody(encs, data, 1<<20); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := decodeBody([]string{"zstd"}, []byte("not zstd"), 1<<20); err == nil || strings.Contains(err.Error(), "magic") {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := decodeBody([]string{"gzip"}, compressBody(t, "gzip", data), 50); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("too large: %v", err)
	}
}

// zstd 压缩的 Responses 请求照常处理。
func TestResponsesCompressedBody(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses",
		bytes.NewReader(compressBody(t, "zstd", []byte(`{"model":"mock-standard","input":"hi"}`))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Authorization", h["Authorization"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Hello from tok_test") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}
