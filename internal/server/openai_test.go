package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/store"
)

// openaiHeaders 导入一个账号、建一个 Key，返回 OpenAI SDK 写法的请求头（Authorization: Bearer）。
func openaiHeaders(t *testing.T, srv *httptest.Server) map[string]string {
	t.Helper()
	h := importAndKey(t, srv)
	return map[string]string{"Authorization": "Bearer " + h["x-api-key"]}
}

func TestChatCompletionsNonStream(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h,
		`{"model":"claude-sonnet-4-5","prompt_cache_key":"conv-1","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello there"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var c struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage openai.Usage `json:"usage"`
	}
	decode(t, resp, &c)
	if c.Object != "chat.completion" || c.Model != "claude-sonnet-4-5" || len(c.Choices) != 1 {
		t.Fatalf("completion = %+v", c)
	}
	if ch := c.Choices[0]; ch.Message.Role != "assistant" || ch.Message.Content != "Hello from ksk_test (claude-sonnet-4.5)." || ch.FinishReason != "stop" {
		t.Fatalf("choice = %+v", ch)
	}
	if u := c.Usage; u.PromptTokens <= 0 || u.CompletionTokens <= 0 || u.TotalTokens != u.PromptTokens+u.CompletionTokens {
		t.Fatalf("usage = %+v", u)
	}

	r := waitUsage(t, st, 1)[0]
	var detail store.UsageDetail
	_ = json.Unmarshal(r.Detail, &detail)
	if r.Protocol != store.ProtocolOpenAI || r.RequestModel != "claude-sonnet-4-5" || r.ResolvedModel != "claude-sonnet-4.5" ||
		detail.Affinity == nil || detail.Affinity.Source != store.SessionPromptCacheKey {
		t.Fatalf("usage record = %+v, affinity = %+v", r, detail.Affinity)
	}
}

// 流式：要了思考时思考文字进 reasoning_content；带 include_usage 时最后一块是用量，再是 [DONE]。
func TestChatCompletionsStream(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h,
		`{"model":"claude-opus-5-5","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"high",
		"messages":[{"role":"user","content":[{"type":"text","text":"stream me"}]}]}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), readBody(resp))
	}
	body := readBody(resp)
	var text, reasoning strings.Builder
	var finish string
	var usage *openai.Usage
	done := false
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *openai.Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		for _, ch := range c.Choices {
			text.WriteString(ch.Delta.Content)
			reasoning.WriteString(ch.Delta.ReasoningContent)
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
		if c.Usage != nil {
			usage = c.Usage
		}
	}
	if text.String() != "Hello from ksk_test (claude-opus-5.5)." || reasoning.String() != "Let me think." || finish != "stop" ||
		usage == nil || usage.PromptTokens <= 0 || !done {
		t.Fatalf("text %q reasoning %q finish %q usage %+v done %v\nbody:\n%s", text.String(), reasoning.String(), finish, usage, done, body)
	}
}

// 错误按 OpenAI 的格式返回：没带 Key、请求体不合法、Key 不允许的模型、没有的模型。
func TestChatCompletionsErrors(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)
	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"opus","allowed_models":["claude-opus-*"]}`)}

	cases := []struct {
		headers map[string]string
		body    string
		status  int
		typ     string
	}{
		{nil, `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"x"}]}`, http.StatusUnauthorized, "authentication_error"},
		{h, `{"model":"claude-sonnet-4-5","n":3,"messages":[{"role":"user","content":"x"}]}`, http.StatusBadRequest, "invalid_request_error"},
		{limited, `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"x"}]}`, http.StatusForbidden, "permission_error"},
		{h, `{"model":"claude-opus-9","messages":[{"role":"user","content":"x"}]}`, http.StatusNotFound, "not_found_error"},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", tc.headers, tc.body)
		var e struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if resp.StatusCode != tc.status || e.Error.Type != tc.typ || e.Error.Message == "" {
			t.Errorf("%s: status %d error %+v, want %d %s", tc.body, resp.StatusCode, e.Error, tc.status, tc.typ)
		}
	}
}

// /v1/models：不带 Anthropic 的头（OpenAI SDK）是 OpenAI 格式；带 anthropic-version 或 x-api-key 是 Anthropic 格式。
func TestModelsFormat(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)
	key := strings.TrimPrefix(h["Authorization"], "Bearer ")

	var list struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/v1/models", h, ""), &list)
	if list.Object != "list" || len(list.Data) == 0 || list.Data[0]["object"] != "model" || list.Data[0]["owned_by"] != "anthropic" {
		t.Fatalf("OpenAI models = %+v", list)
	}
	var one map[string]any
	decode(t, doReq(t, srv, http.MethodGet, "/v1/models/claude-opus-5-5", h, ""), &one)
	if one["id"] != "claude-opus-5-5" || one["object"] != "model" {
		t.Fatalf("OpenAI model = %v", one)
	}

	for _, ah := range []map[string]string{
		{"Authorization": "Bearer " + key, "anthropic-version": "2023-06-01"},
		{"x-api-key": key},
	} {
		var al struct {
			Data []map[string]any `json:"data"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/v1/models", ah, ""), &al)
		if len(al.Data) == 0 || al.Data[0]["type"] != "model" || al.Data[0]["display_name"] == nil {
			t.Fatalf("Anthropic models with %v = %+v", ah, al)
		}
	}
}

// OpenAI 格式的流式响应也补 ping（SSE 注释行），只在块和块之间。
func TestChatCompletionsPing(t *testing.T) {
	old := pingInterval
	pingInterval = 30 * time.Millisecond
	t.Cleanup(func() { pingInterval = old })

	pr, pw := io.Pipe()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		out := newSSEWriter(rec, commentPing)
		convertStream(pr, openai.NewStreamer(out, "m", false))
		out.Close()
		close(done)
	}()
	_, _ = pw.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\"}\n\n"))
	time.Sleep(150 * time.Millisecond)
	_, _ = pw.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"))
	_ = pw.Close()
	<-done

	events := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n\n"), "\n\n")
	var kinds []string
	for _, ev := range events {
		switch {
		case ev == ": ping":
			if n := len(kinds); n == 0 || kinds[n-1] != "ping" {
				kinds = append(kinds, "ping")
			}
		case strings.Contains(ev, `"role":"assistant"`):
			kinds = append(kinds, "role")
		case strings.Contains(ev, `"content":"hi"`):
			kinds = append(kinds, "text")
		case strings.Contains(ev, `"finish_reason":"stop"`):
			kinds = append(kinds, "finish")
		case ev == "data: [DONE]":
			kinds = append(kinds, "done")
		default:
			t.Fatalf("unexpected event %q", ev)
		}
	}
	if got := strings.Join(kinds, ","); got != "role,ping,text,finish,done" {
		t.Fatalf("events = %s\n%s", got, rec.Body.String())
	}
}
