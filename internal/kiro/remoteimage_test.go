package kiro

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var pngBytes = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},          // 环回
		{"10.0.0.1", false},           // 私网
		{"192.168.1.1", false},        // 私网
		{"172.16.0.1", false},         // 私网
		{"169.254.169.254", false},    // 链路本地（云元数据）
		{"100.64.0.1", false},         // CGNAT
		{"198.18.0.1", false},         // 基准测试
		{"192.0.2.1", false},          // 文档
		{"224.0.0.1", false},          // 组播
		{"::1", false},                // IPv6 环回
		{"fd00::1", false},            // ULA
		{"fe80::1", false},            // 链路本地
		{"2002:0808:0808::1", false},  // 6to4
		{"2001:0:0:0:0:0:0:1", false}, // Teredo
		{"::ffff:127.0.0.1", false},   // IPv4 映射的环回
	}
	for _, c := range cases {
		if got := isPublicIP(net.ParseIP(c.ip)); got != c.want {
			t.Errorf("isPublicIP(%s) = %v，应为 %v", c.ip, got, c.want)
		}
	}
}

// safeDial 在解析到非公网 IP 或非默认端口时直接拒绝，不发起连接。
func TestSafeDialRejects(t *testing.T) {
	d := &net.Dialer{}
	if _, err := safeDial(context.Background(), d, "tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("环回地址应被拒绝")
	}
	if _, err := safeDial(context.Background(), d, "tcp", "example.com:8080"); err == nil {
		t.Fatal("非默认端口应被拒绝")
	}
}

// imageServer 起一个本地假图片服务，换掉下载用的客户端（绕过 SSRF 限制），返回服务地址和请求计数。
func imageServer(t *testing.T, handler http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	old := imageClientFactory
	imageClientFactory = func() *http.Client { return srv.Client() }
	t.Cleanup(func() { imageClientFactory = old })
	return srv.URL, &hits
}

func parseMessagesRequest(t *testing.T, body string) *MessagesRequest {
	t.Helper()
	var req MessagesRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	return &req
}

// 用户消息里的和工具结果里的图片地址都换成 base64；同一地址只下载一次；base64 图片、助手消息、非 http 地址不动。
func TestInlineRemoteImages(t *testing.T) {
	base, hits := imageServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(pngBytes) })
	req := parseMessagesRequest(t, `{"model":"m","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"url","url":"`+base+`/a.png"}},
			{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"AAAA"}},
			{"type":"image","source":{"type":"url","url":"ftp://example.com/x.png"}}]},
		{"role":"assistant","content":[{"type":"image","source":{"type":"url","url":"`+base+`/assistant.png"}},
			{"type":"tool_use","id":"t1","name":"shot","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"done"},
			{"type":"image","source":{"type":"url","url":"`+base+`/a.png"}},{"type":"image","source":{"type":"url","url":"`+base+`/b.png"}}]}]}]}`)
	n, err := InlineRemoteImages(context.Background(), req)
	if err != nil || n != 2 || hits.Load() != 2 {
		t.Fatalf("应下载 2 张：n=%d hits=%d err=%v", n, hits.Load(), err)
	}
	want := Source{Type: "base64", MediaType: "image/png", Data: base64.StdEncoding.EncodeToString(pngBytes)}
	user := req.Messages[0].Content
	if *user[1].Source != want || user[2].Source.Data != "AAAA" || user[3].Source.Type != "url" {
		t.Fatalf("用户消息 = %+v %+v %+v", user[1].Source, user[2].Source, user[3].Source)
	}
	if req.Messages[1].Content[0].Source.Type != "url" {
		t.Fatal("助手消息里的图片不该下载")
	}
	result, err := decodeContent(req.Messages[2].Content[0].ResultContent)
	if err != nil || len(result) != 3 || result[0].Text != "done" || *result[1].Source != want || *result[2].Source != want {
		t.Fatalf("工具结果 = %s", req.Messages[2].Content[0].ResultContent)
	}
}

// 超过张数不下载；合计超过大小、不是图片、对方返回错误时给客户端可见的通用说明。
func TestInlineRemoteImagesErrors(t *testing.T) {
	var body []byte
	status := http.StatusOK
	base, hits := imageServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
	images := func(n int) *MessagesRequest {
		var parts []string
		for i := range n {
			parts = append(parts, `{"type":"image","source":{"type":"url","url":"`+base+`/`+string(rune('a'+i))+`.png"}}`)
		}
		return parseMessagesRequest(t, `{"model":"m","messages":[{"role":"user","content":[`+strings.Join(parts, ",")+`]}]}`)
	}
	check := func(name string, req *MessagesRequest, want string) {
		t.Helper()
		_, err := InlineRemoteImages(context.Background(), req)
		var rie *RemoteImageError
		if !errors.As(err, &rie) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), base) {
			t.Errorf("%s: err = %v，应含 %q 且不带地址", name, err, want)
		}
	}

	check("张数", images(maxRemoteImages+1), "at most 8")
	if hits.Load() != 0 {
		t.Fatal("超过张数时不该下载")
	}
	body = append(append([]byte{}, pngBytes...), make([]byte, maxRemoteImageBytes)...)
	check("大小", images(1), "size limit")
	body = []byte("<html>not an image</html>")
	check("格式", images(1), "supported image")
	status = http.StatusNotFound
	check("状态码", images(1), "successful response")
}

func TestSniffImageMime(t *testing.T) {
	for data, want := range map[string]string{
		"\xff\xd8\xff\xe0":         "image/jpeg",
		string(pngBytes):           "image/png",
		"GIF89a..":                 "image/gif",
		"RIFF\x00\x00\x00\x00WEBP": "image/webp",
	} {
		if got, ok := sniffImageMime([]byte(data)); !ok || got != want {
			t.Errorf("sniff %q = %q %v，应为 %s", data, got, ok, want)
		}
	}
	if _, ok := sniffImageMime([]byte("not an image")); ok {
		t.Fatal("非图片应识别失败")
	}
}
