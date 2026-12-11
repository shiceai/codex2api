package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// dialResponsesWS 用 Key 连 /v1/responses 的 WebSocket。
func dialResponsesWS(t *testing.T, srv *httptest.Server, auth map[string]string) *websocket.Conn {
	t.Helper()
	h := http.Header{}
	for k, v := range auth {
		h.Set(k, v)
	}
	c, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses",
		&websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if got := resp.Header.Get(headerWSMaxMessage); got != strconv.Itoa(inboundBodyLimit) {
		t.Fatalf("max message header: %q", got)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

// wsTurn 发一条消息，读到终止事件（完成、失败、错误）为止，返回所有事件。
func wsTurn(t *testing.T, c *websocket.Conn, msg string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	var events []map[string]any
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (events %v)", err, events)
		}
		var ev map[string]any
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("event %s: %v", data, err)
		}
		events = append(events, ev)
		switch ev["type"] {
		case "response.completed", "response.failed", "response.incomplete", "error":
			return events
		}
	}
}

// last 返回最后一个事件；completedID 返回完成的响应 ID。
func last(events []map[string]any) map[string]any { return events[len(events)-1] }

func completedID(t *testing.T, events []map[string]any) string {
	t.Helper()
	ev := last(events)
	if ev["type"] != "response.completed" {
		t.Fatalf("not completed: %v", ev)
	}
	return ev["response"].(map[string]any)["id"].(string)
}

func userItem(text string) string {
	return `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}`
}

// waitClose 等服务端断开连接，返回关闭码。
func waitClose(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("连接没有断开")
			}
			return websocket.CloseStatus(err)
		}
	}
}

// 每条 response.create 当作一个流式 Responses 请求：事件逐条发回；previous_response_id 指上一个响应时网关拼回完整
// 对话、去掉它；指别的响应时照原样发；不认识的消息、出错的请求回错误事件，连接不断。用量记成 WebSocket 客户端。
func TestResponsesWebSocket(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	c := dialResponsesWS(t, srv, importAndKey(t, srv))

	inputOf := func() []any {
		in, _ := up.LastBody(testToken)["input"].([]any)
		return in
	}
	ev := wsTurn(t, c, `{"type":"response.create","model":"mock-standard","input":[`+userItem("q1")+`],"prompt_cache_key":"c1"}`)
	id1 := completedID(t, ev)
	if ev[0]["type"] != "response.created" || up.LastHeader(testToken).Get(mockupstream.ClientWebSocketHeader) != "1" {
		t.Fatalf("first turn: %v %v", ev[0], up.LastHeader(testToken))
	}

	// 增量：拼回上一轮的输入和输出。
	completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","previous_response_id":"`+id1+`","input":[`+userItem("q2")+`],"prompt_cache_key":"c1"}`))
	body := up.LastBody(testToken)
	in := inputOf()
	if _, has := body["previous_response_id"]; has || len(in) != 3 || in[1].(map[string]any)["role"] != "assistant" ||
		in[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "q2" {
		t.Fatalf("expanded: %v", body)
	}

	// 指别的响应：照原样发，这次的完整输入不知道，下一个请求指它时也照原样发。
	id3 := completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","previous_response_id":"resp_other","input":[`+userItem("q3")+`]}`))
	if up.LastBody(testToken)["previous_response_id"] != "resp_other" || len(inputOf()) != 1 {
		t.Fatalf("unknown previous: %v", up.LastBody(testToken))
	}
	completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","previous_response_id":"`+id3+`","input":[`+userItem("q4")+`]}`))
	if up.LastBody(testToken)["previous_response_id"] != id3 || len(inputOf()) != 1 {
		t.Fatalf("after unknown previous: %v", up.LastBody(testToken))
	}

	// 出错回错误事件，连接还能用。
	for _, tc := range []struct{ msg, want string }{
		{`{"type":"response.interrupt"}`, "unsupported message type"},
		{`not json`, "JSON object"},
		{`{"type":"response.create","input":[]}`, "model"},
	} {
		e := last(wsTurn(t, c, tc.msg))
		if e["type"] != "error" || e["status"] != float64(http.StatusBadRequest) ||
			!strings.Contains(e["error"].(map[string]any)["message"].(string), tc.want) {
			t.Fatalf("%s: %v", tc.msg, e)
		}
	}
	// 字符串的输入照原样发，下一轮拼回时当作一条用户消息。
	id5 := completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","input":"hi"}`))
	if up.LastBody(testToken)["input"] != "hi" {
		t.Fatalf("string input: %v", up.LastBody(testToken))
	}
	completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","previous_response_id":"`+id5+`","input":"again"}`))
	if in := inputOf(); len(in) != 3 || in[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "hi" ||
		in[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "again" {
		t.Fatalf("string input expanded: %v", in)
	}

	// 用量：成功的 6 条都记成 WebSocket 客户端（出错的 3 条没到执行层，不记）。
	for _, l := range waitUsage(t, st, 6) {
		var d store.UsageDetail
		if err := json.Unmarshal(l.Detail, &d); err != nil || d.Transport == nil || d.Transport.Client != store.TransportWebSocket {
			t.Fatalf("usage transport: %s", l.Detail)
		}
	}
}

// Key 不允许的模型、上游失败都回错误事件；不是 WebSocket 的 GET 回 405。
func TestResponsesWebSocketErrors(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	key := createTestKey(t, srv, `{"name":"limited","allowed_models":["mock-standard"]}`)
	auth := map[string]string{"Authorization": "Bearer " + key}
	c := dialResponsesWS(t, srv, auth)

	e := last(wsTurn(t, c, `{"type":"response.create","model":"mock-max","input":[]}`))
	if e["type"] != "error" || e["status"] != float64(http.StatusForbidden) {
		t.Fatalf("model not allowed: %v", e)
	}
	up.Script(testToken, http.StatusBadRequest)
	if e := last(wsTurn(t, c, `{"type":"response.create","model":"mock-standard","input":[]}`)); e["type"] != "error" || e["status"] != float64(http.StatusBadRequest) {
		t.Fatalf("upstream 400: %v", e)
	}
	completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","input":[]}`))

	if resp := doReq(t, srv, http.MethodGet, "/v1/responses", auth, ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("plain GET: %d", resp.StatusCode)
	}
}

// 空闲太久断开；记着的对话合计超过上限时先断开空闲最久的连接，自己那条照常续接。
func TestResponsesWebSocketIdleAndLimit(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	svc.wsIn.mu.Lock()
	svc.wsIn.idle = 200 * time.Millisecond
	svc.wsIn.mu.Unlock()
	idle := dialResponsesWS(t, srv, auth)
	completedID(t, wsTurn(t, idle, `{"type":"response.create","model":"mock-standard","input":[]}`))
	if code := waitClose(t, idle); code != websocket.StatusNormalClosure {
		t.Fatalf("idle close: %d", code)
	}

	svc.wsIn.mu.Lock()
	svc.wsIn.idle = time.Minute
	svc.wsIn.mu.Unlock()
	turn := `{"type":"response.create","model":"mock-standard","input":[` + userItem("q1") + `]}`
	a := dialResponsesWS(t, srv, auth)
	completedID(t, wsTurn(t, a, turn))
	// 服务端先把 completed 发给客户端再记对话，等它记上。
	var one int64
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		svc.wsIn.mu.Lock()
		if one = svc.wsIn.total; one > 0 {
			svc.wsIn.limit = one + one/2 // 放得下一份，放不下两份
		}
		svc.wsIn.mu.Unlock()
		if one > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("history not kept")
		}
	}
	b := dialResponsesWS(t, srv, auth)
	id := completedID(t, wsTurn(t, b, turn))
	if code := waitClose(t, a); code != websocket.StatusNormalClosure {
		t.Fatalf("evicted close: %d", code)
	}
	completedID(t, wsTurn(t, b, `{"type":"response.create","model":"mock-standard","previous_response_id":"`+id+`","input":[`+userItem("q2")+`]}`))
	if in, _ := up.LastBody(testToken)["input"].([]any); len(in) != 3 {
		t.Fatalf("kept connection should expand: %v", up.LastBody(testToken))
	}
}

// 关服务：空闲的连接以 1012 断开，新连接被拒；还在生成的到期后直接断开。
func TestResponsesWebSocketShutdown(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	idle := dialResponsesWS(t, srv, auth)
	busy := dialResponsesWS(t, srv, auth)
	up.Script(testToken, mockupstream.StallStream)
	if err := busy.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"mock-standard","input":[]}`)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		gen, _ := up.Calls(testToken)
		if gen == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request not started")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.CloseWebSockets(ctx)
		close(done)
	}()
	if code := waitClose(t, idle); code != websocket.StatusServiceRestart {
		t.Fatalf("idle: %d", code)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseWebSockets did not return")
	}
	if code := waitClose(t, busy); code == websocket.StatusNormalClosure {
		t.Fatalf("busy connection should be cut: %d", code)
	}
	h := http.Header{}
	for k, v := range auth {
		h.Set(k, v)
	}
	_, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", &websocket.DialOptions{HTTPHeader: h})
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("new connection while closing: %v %v", err, resp)
	}
}
