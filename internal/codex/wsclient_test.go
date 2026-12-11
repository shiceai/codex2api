package codex

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 预热经 WebSocket 发，下一个请求照官方 CLI 带上预热的响应 ID、输入发完整的；走不了 WebSocket 时网关自己回空响应，
// 不发给上游（上游的 HTTP 不收 generate）。
func TestPrewarm(t *testing.T) {
	ctx := context.Background()
	prewarm := func(ws bool) *upstream.Request {
		req := wsRequest("c", "[]", nil)
		req.Body = []byte(`{"model":"m","input":[],"generate":false}`)
		req.WebSocket = ws
		return req
	}

	f := &wsBackend{}
	a, hc := newWSAdapter(t, f)
	call, err := a.Send(ctx, hc, wsAccount, "at", prewarm(true))
	if err != nil || call.Proto != "websocket" {
		t.Fatalf("预热应走 WebSocket：%v %v", call, err)
	}
	readAll(t, call)
	call, err = a.Send(ctx, hc, wsAccount, "at", wsRequest("c", "["+user1+"]", nil))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	if len(f.frames) != 2 || f.frames[0]["generate"] != false || f.frames[1]["previous_response_id"] != "resp_1" ||
		len(f.frames[1]["input"].([]any)) != 1 {
		t.Fatalf("预热之后的请求应指向预热：%v", f.frames)
	}

	f = &wsBackend{}
	a, hc = newWSAdapter(t, f)
	call, err = a.Send(ctx, hc, wsAccount, "at", prewarm(false))
	if err != nil {
		t.Fatal(err)
	}
	if types := readAll(t, call); !slices.Equal(types, []string{"response.created", "response.completed"}) ||
		call.Proto != "" || len(f.posts) != 0 || len(f.handshakes) != 0 {
		t.Fatalf("走不了 WebSocket 的预热应由网关回：%v proto=%q posts=%d", types, call.Proto, len(f.posts))
	}
}

// 客户端是 WebSocket 时轮次状态写成 codex.response.metadata 事件：上游 WebSocket 上的照转（去掉目录版本标记），
// HTTP 响应头里的放在事件流最前面；不是时不转（HTTP 客户端从响应头拿）。
func TestClientWebSocketTurnState(t *testing.T) {
	ctx := context.Background()
	f := &wsBackend{postTurnState: "ts-http"}
	a, hc := newWSAdapter(t, f)
	send := func(req *upstream.Request) []string {
		t.Helper()
		call, err := a.Send(ctx, hc, wsAccount, "at", req)
		if err != nil {
			t.Fatal(err)
		}
		return readAll(t, call)
	}

	req := wsRequest("c", "[]", nil)
	if types := send(req); slices.Contains(types, "codex.response.metadata") {
		t.Fatalf("HTTP 客户端不该收到 codex.response.metadata：%v", types)
	}
	req = wsRequest("c", "[]", nil)
	req.ClientWebSocket = true
	if types := send(req); !slices.Contains(types, "codex.response.metadata") {
		t.Fatalf("上游 WebSocket 的轮次状态应转给 WebSocket 客户端：%v", types)
	}
	// 转给客户端的事件里没有上游的目录版本标记（网关的目录不带 ETag，CLI 拿到会每次重取目录）。
	req = wsRequest("c", "[]", nil)
	req.ClientWebSocket = true
	call, err := a.Send(ctx, hc, wsAccount, "at", req)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := io.ReadAll(call.Stream); !strings.Contains(string(raw), "x-codex-turn-state") || strings.Contains(string(raw), "x-models-etag") {
		t.Fatalf("应转轮次状态、不转目录版本标记：%s", raw)
	}
	req = wsRequest("c", "[]", nil)
	req.ClientWebSocket, req.WebSocket = true, false
	if types := send(req); len(types) == 0 || types[0] != "codex.response.metadata" {
		t.Fatalf("HTTP 响应头里的轮次状态应放在最前面：%v", types)
	}
}

// 改走 HTTP 时，WebSocket 客户端写在 client_metadata 里的 Responses Lite 还原成请求头，只在 WebSocket 帧上才有的
// 字段去掉。
func TestHTTPFrame(t *testing.T) {
	f := &wsBackend{}
	a, hc := newWSAdapter(t, f)
	req := &upstream.Request{Model: "m", Body: []byte(`{"model":"m","input":[],"client_metadata":{"session_id":"s",` +
		`"` + metaLite + `":"true","` + metaStartTime + `":"1"}}`)}
	call, err := a.Send(context.Background(), hc, wsAccount, "at", req)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	if len(f.posts) != 1 || f.posts[0].Get(headerLite) != "true" {
		t.Fatalf("Lite 应还原成请求头：%v", f.posts)
	}
	if bytes.Contains(call.Sent, []byte(metaLite)) || bytes.Contains(call.Sent, []byte(metaStartTime)) ||
		!bytes.Contains(call.Sent, []byte(`"client_metadata"`)) {
		t.Fatalf("请求体：%s", call.Sent)
	}
	if h := (http.Header{}); !bytes.Equal(httpFrame([]byte(`{"input":[]}`), h), []byte(`{"input":[]}`)) || len(h) != 0 {
		t.Fatal("没有这些字段时应原样返回")
	}
}
