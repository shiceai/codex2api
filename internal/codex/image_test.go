package codex

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 生图：请求头照实抓（关了 WebSocket 时不带 version），客户端的 Codex 协议头按账号映射后转发，托管认证头不转；
// 请求体换上模型、紧凑、不压缩，字段顺序不变；响应体原样交回，Set-Cookie 记下、下次带上。改图发到 edits。
func TestSendImage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, now)
	c := &credential{AccessToken: "at-1", AccountID: "acct-1", InstallationID: "inst-1"}
	acc := upstream.Account{ID: 7, Credential: c.encode()}
	client := http.Header{}
	client.Set("X-Codex-Image-Turn-Id", "turn-1")
	client.Set("X-Codex-Turn-Metadata", `{"session_id":"sess-1","turn_id":"turn-1","model":"gpt-5.5"}`)
	client.Set("X-Openai-Actor-Authorization", "proxy-managed")
	body := "{\n  \"prompt\": \"a <cat>\",\n  \"background\": \"opaque\",\n  \"model\": \"alias\",\n  \"quality\": \"auto\",\n  \"size\": \"auto\"\n}"
	call, err := a.SendImage(context.Background(), hc, acc, "at-live", &upstream.Request{Op: upstream.OpImageGeneration,
		Model: "gpt-image-2", Body: []byte(body), Header: client})
	if err != nil || call.Status != http.StatusOK || call.Stream != nil {
		t.Fatalf("send: %+v %v", call, err)
	}
	out, _ := io.ReadAll(call.Body)
	call.Body.Close()
	if u := upstream.ImageUsage(out); u == nil || u.InputTokens != 12 || u.OutputTokens != 1056 {
		t.Fatalf("响应体应原样交回：%s", out)
	}
	want := `{"prompt":"a <cat>","background":"opaque","model":"gpt-image-2","quality":"auto","size":"auto"}`
	if f.imagePath != "/backend-api"+imageGenerationsPath || f.imageBody != want || string(call.Sent) != want {
		t.Fatalf("请求：%s %s", f.imagePath, f.imageBody)
	}
	h := f.lastHeader
	for k, v := range map[string]string{"Authorization": "Bearer at-live", "Chatgpt-Account-Id": "acct-1", "Originator": clientOriginator,
		"Version": "", "User-Agent": "codex_exec/" + baseClientVersion + " (Debian 12.0.0; x86_64) xterm-256color (codex_exec; " + baseClientVersion + ")",
		"Accept": "*/*", "Content-Type": "application/json", "Content-Encoding": "", "X-Codex-Image-Turn-Id": "turn-1",
		"X-Openai-Actor-Authorization": "", "X-Codex-Installation-Id": "", "Cookie": ""} {
		if got := h.Get(k); got != v {
			t.Errorf("请求头 %s = %q，应为 %q", k, got, v)
		}
	}
	meta := gjson.Parse(h.Get("X-Codex-Turn-Metadata"))
	if meta.Get("session_id").String() != scopedID("inst-1", "sess-1") || meta.Get("turn_id").String() != "turn-1" {
		t.Errorf("turn metadata 应按账号映射会话 ID、保留轮次 ID：%s", meta.Raw)
	}

	// 改图：开着 WebSocket 时带 version，带上上次记下的 Cookie。
	edit := `{"prompt":"green","images":[{"image_url":"data:image/png;base64,AAAA"}]}`
	call, err = a.SendImage(context.Background(), hc, acc, "at-live", &upstream.Request{Op: upstream.OpImageEdit,
		Model: "gpt-image-2", Body: []byte(edit), WebSocket: true})
	if err != nil || call.Status != http.StatusOK {
		t.Fatalf("edit: %+v %v", call, err)
	}
	call.Body.Close()
	if f.imagePath != "/backend-api"+imageEditsPath || f.imageBody != strings.TrimSuffix(edit, "}")+`,"model":"gpt-image-2"}` {
		t.Fatalf("改图请求：%s %s", f.imagePath, f.imageBody)
	}
	if f.lastHeader.Get("Version") != baseClientVersion || f.lastHeader.Get("Cookie") != "__cf_bm=img1" {
		t.Fatalf("改图请求头：version %q cookie %q", f.lastHeader.Get("Version"), f.lastHeader.Get("Cookie"))
	}
	if _, err := a.SendImage(context.Background(), hc, acc, "at-live", &upstream.Request{Op: upstream.OpImageGeneration,
		Model: "gpt-image-2", Body: []byte(`[1]`)}); err == nil {
		t.Fatal("请求体不是对象时应报错")
	}
}

// 生图请求头的顺序照实抓：version、两个 Codex 协议头、令牌和账号、内容类型、客户端身份、accept 系列、Cookie，最后
// host 和 content-length。
func TestOrderedImageHeaders(t *testing.T) {
	h := http.Header{}
	for k, v := range map[string]string{"Cookie": "c=1", "Accept-Encoding": "zstd,gzip", "Accept": "*/*", "User-Agent": "ua",
		"Originator": "codex_exec", "Content-Type": "application/json", "Chatgpt-Account-Id": "acct", "Authorization": "Bearer x",
		"X-Codex-Turn-Metadata": "{}", "X-Codex-Image-Turn-Id": "t", "Version": "1.0.0"} {
		h.Set(k, v)
	}
	got := orderedHeaders(h, httpImageHeaderOrder, "chatgpt.com", 116)
	want := append(append([]string{}, httpImageHeaderOrder...), "host", "content-length")
	if len(got) != len(want) {
		t.Fatalf("头数量 %d：%+v", len(got), got)
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("第 %d 个头是 %q，应为 %q", i, got[i].Name, name)
		}
	}
}

// Free 不能生图，其余套餐（含不知道的）能。
func TestCanImage(t *testing.T) {
	a := &Adapter{}
	for plan, want := range map[string]bool{"Free": false, "Go": true, "Plus": true, "Pro": true, "": true} {
		if got := a.CanImage(plan); got != want {
			t.Errorf("CanImage(%q) = %v", plan, got)
		}
	}
}
