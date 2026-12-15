package codex

import (
	"context"
	"io"
	"strings"
	"testing"
)

// 事件里的实际模型：response.headers 优先，其次顶层 headers；头名不分大小写，也认 x-openai-model，值可以是数组。
func TestEventModel(t *testing.T) {
	for raw, want := range map[string]string{
		`{"type":"codex.response.metadata","headers":{"OpenAI-Model":"gpt-5.2"}}`:                                "gpt-5.2",
		`{"type":"codex.response.metadata","headers":{"x-openai-model":["gpt-5.2","x"]}}`:                        "gpt-5.2",
		`{"type":"response.created","response":{"headers":{"openai-model":"a"}},"headers":{"openai-model":"b"}}`: "a",
		`{"type":"response.created","response":{"headers":{"other":"a"}},"headers":{"openai-model":"b"}}`:        "b",
		`{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"ts"}}`:                               "",
		`{"type":"response.created","response":{"id":"r"}}`:                                                      "",
	} {
		if got := eventModel([]byte(raw)); got != want {
			t.Errorf("%s: got %q, want %q", raw, got, want)
		}
	}
	if rerouted("", "gpt-5.5") || rerouted("GPT-5.5", "gpt-5.5") || !rerouted("gpt-5.2", "gpt-5.5") {
		t.Fatal("rerouted")
	}
}

// 上游报的实际模型：HTTP 取响应头；WebSocket 取这一轮的元数据事件，没有时取握手响应头。和请求的不同时把 openai-model
// 回给客户端：HTTP 客户端是响应头，WebSocket 客户端是元数据事件（事件里报的照转，只在握手时报的补一个放在最前面）；
// 只差大小写的不回。
func TestServedModel(t *testing.T) {
	ctx := context.Background()
	f := &wsBackend{served: "gpt-5.2", postTurnState: "ts-h"}
	a, hc := newWSAdapter(t, f)

	req := wsRequest("", "["+user1+"]", nil)
	call, err := a.Send(ctx, hc, wsAccount, "at-live", req)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	if call.Proto == "websocket" || call.ServedModel != "gpt-5.2" || call.ClientHeader.Get(headerServedModel) != "gpt-5.2" {
		t.Fatalf("http: proto=%s served=%q header=%v", call.Proto, call.ServedModel, call.ClientHeader)
	}
	req.ClientWebSocket = true
	if call, err = a.Send(ctx, hc, wsAccount, "at-live", req); err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(call.Stream)
	first, _, _ := strings.Cut(string(raw), "\n\n")
	if !strings.Contains(first, "codex.response.metadata") || !strings.Contains(first, `"openai-model":"gpt-5.2"`) ||
		!strings.Contains(first, `"x-codex-turn-state":"ts-h"`) {
		t.Fatalf("http to a websocket client should start with the metadata event: %s", raw)
	}
	f.mu.Lock()
	f.served = "GPT-5.5"
	f.mu.Unlock()
	req.ClientWebSocket = false
	if call, err = a.Send(ctx, hc, wsAccount, "at-live", req); err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	if call.ServedModel != "GPT-5.5" || call.ClientHeader.Get(headerServedModel) != "" {
		t.Fatalf("same model in another case: served=%q header=%v", call.ServedModel, call.ClientHeader)
	}

	// WebSocket：握手报的，给 WebSocket 客户端补一个元数据事件。
	f.mu.Lock()
	f.served = "gpt-5.2"
	f.mu.Unlock()
	req = wsRequest("conv-1", "["+user1+"]", nil)
	req.ClientWebSocket = true
	if call, err = a.Send(ctx, hc, wsAccount, "at-live", req); err != nil {
		t.Fatal(err)
	}
	types := readAll(t, call)
	if call.Proto != "websocket" || call.ServedModel != "gpt-5.2" || len(types) == 0 || types[0] != "codex.response.metadata" ||
		strings.Count(strings.Join(types, ","), "codex.response.metadata") != 2 {
		t.Fatalf("ws handshake: proto=%s served=%q events=%v", call.Proto, call.ServedModel, types)
	}
	// 这一轮的元数据事件报的优先；WebSocket 客户端照转上游的事件，不另补。
	f.mu.Lock()
	f.servedEvent = "gpt-5.1"
	f.mu.Unlock()
	req = wsRequest("conv-1", "["+user1+","+echo1+","+user2+"]", nil)
	req.ClientWebSocket = true
	if call, err = a.Send(ctx, hc, wsAccount, "at-live", req); err != nil {
		t.Fatal(err)
	}
	types = readAll(t, call)
	if !call.Reused || call.ServedModel != "gpt-5.1" || call.ClientHeader.Get(headerServedModel) != "gpt-5.1" ||
		strings.Count(strings.Join(types, ","), "codex.response.metadata") != 1 {
		t.Fatalf("ws event: reused=%v served=%q header=%v events=%v", call.Reused, call.ServedModel, call.ClientHeader, types)
	}
	if len(f.posts) != 3 {
		t.Fatalf("posts: %d", len(f.posts))
	}
}
