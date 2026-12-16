package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// Chat Completions 非流式：请求转成 Responses 发上游（system 改 developer、要思考摘要、会话头做缓存路由键），结果转回
// chat.completion；用量记 openai 接口，会话按请求头认。
func TestChatCompletionsNonStream(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	h["X-Session-Id"] = "chat-sess"

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h,
		`{"model":"mock-standard","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var r struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role             string `json:"role"`
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	decode(t, resp, &r)
	if !strings.HasPrefix(r.ID, "chatcmpl-") || r.Object != "chat.completion" || r.Model != "mock-standard" || len(r.Choices) != 1 {
		t.Fatalf("response = %+v", r)
	}
	if m := r.Choices[0].Message; m.Role != "assistant" || m.Content != "Hello from tok_test (mock-standard)." || r.Choices[0].FinishReason != "stop" {
		t.Fatalf("message = %+v", r.Choices[0])
	}
	if r.Usage.PromptTokens != 30 || r.Usage.CompletionTokens != 7 || r.Usage.PromptTokensDetails.CachedTokens != 20 {
		t.Fatalf("usage = %+v", r.Usage)
	}
	sent := up.LastBody(testToken)
	input, _ := sent["input"].([]any)
	if len(input) != 2 || input[0].(map[string]any)["role"] != "developer" || sent["prompt_cache_key"] != "chat-sess" ||
		sent["reasoning"].(map[string]any)["summary"] != "auto" {
		t.Fatalf("sent body = %v", sent)
	}
	rec := waitUsage(t, st, 1)[0]
	var detail store.UsageDetail
	_ = json.Unmarshal(rec.Detail, &detail)
	if rec.Protocol != store.ProtocolOpenAI || rec.RequestModel != "mock-standard" || rec.Stream ||
		detail.Affinity == nil || detail.Affinity.Source != store.SessionHeader {
		t.Fatalf("usage record = %+v, affinity = %+v", rec, detail.Affinity)
	}
}

// Chat Completions 流式：role、思考摘要、正文、finish_reason、用量块、[DONE]；中途出错时补错误块和 [DONE]。
func TestChatCompletionsStream(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h, `{"model":"mock-max","stream":true,
		"stream_options":{"include_usage":true},"reasoning_effort":"high","service_tier":"flex","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var content, reasoning strings.Builder
	var finish string
	var usage int
	blocks := strings.Split(strings.TrimSpace(readBody(resp)), "\n\n")
	if blocks[len(blocks)-1] != "data: [DONE]" {
		t.Fatalf("last block %q", blocks[len(blocks)-1])
	}
	for _, b := range blocks[:len(blocks)-1] {
		var c struct {
			Object  string `json:"object"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				TotalTokens int `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(b, "data: ")), &c); err != nil || c.Object != "chat.completion.chunk" {
			t.Fatalf("chunk %q: %v", b, err)
		}
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
			reasoning.WriteString(ch.Delta.ReasoningContent)
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
		if c.Usage != nil {
			usage = c.Usage.TotalTokens
		}
	}
	if content.String() != "Hello from tok_test (mock-max)." || reasoning.String() != "Let me think." || finish != "stop" || usage != 37 {
		t.Fatalf("content %q reasoning %q finish %q usage %d", content.String(), reasoning.String(), finish, usage)
	}
	if rec := waitUsage(t, st, 1)[0]; !rec.Stream || rec.Reasoning != "high" || rec.ServiceTier != "flex" || rec.Protocol != store.ProtocolOpenAI {
		t.Fatalf("usage record = %+v", rec)
	}

	up.Script(testToken, mockupstream.MidStreamError)
	resp = doReq(t, srv, http.MethodPost, "/v1/chat/completions", h, `{"model":"mock-max","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := readBody(resp)
	if !strings.Contains(body, `"error":{`) || !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("mid-stream error body: %s", body)
	}
}

// Anthropic Messages 非流式（x-api-key 鉴权）：结果转成 message，开了思考时带 thinking 块；用量里读缓存另列；
// Claude Code 的会话头做缓存路由键，用量记 anthropic 接口。
func TestMessagesNonStream(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	h := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"cc"}`), "anthropic-version": "2023-06-01",
		"X-Claude-Code-Session-Id": "cc-sess"}

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"mock-standard","max_tokens":1024,
		"thinking":{"type":"enabled","budget_tokens":2000},"system":"be brief","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var m struct {
		Type       string           `json:"type"`
		Role       string           `json:"role"`
		Model      string           `json:"model"`
		Content    []map[string]any `json:"content"`
		StopReason string           `json:"stop_reason"`
		Usage      map[string]int   `json:"usage"`
	}
	decode(t, resp, &m)
	if m.Type != "message" || m.Role != "assistant" || m.Model != "mock-standard" || m.StopReason != "end_turn" ||
		len(m.Content) != 1 || m.Content[0]["type"] != "text" || m.Content[0]["text"] != "Hello from tok_test (mock-standard)." {
		t.Fatalf("message = %+v", m)
	}
	if m.Usage["input_tokens"] != 10 || m.Usage["cache_read_input_tokens"] != 20 || m.Usage["output_tokens"] != 7 {
		t.Fatalf("usage = %v", m.Usage)
	}
	sent := up.LastBody(testToken)
	if sent["prompt_cache_key"] != "cc-sess" || sent["reasoning"].(map[string]any)["effort"] != "medium" {
		t.Fatalf("sent body = %v", sent)
	}
	rec := waitUsage(t, st, 1)[0]
	if rec.Protocol != store.ProtocolAnthropic || rec.Reasoning != "medium" {
		t.Fatalf("usage record = %+v", rec)
	}
}

// Messages 要的推理强度模型不支持时，按模型目录里的档位往下取最近的一档（mock-standard 只到 high）。
func TestMessagesEffortFollowsModelLevels(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	h := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"cc"}`), "anthropic-version": "2023-06-01"}

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"mock-standard","max_tokens":1024,
		"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	_ = readBody(resp)
	if sent := up.LastBody(testToken); sent["reasoning"].(map[string]any)["effort"] != "high" {
		t.Fatalf("sent body = %v", sent)
	}
	if rec := waitUsage(t, st, 1)[0]; rec.Reasoning != "high" {
		t.Fatalf("usage record = %+v", rec)
	}
}

// Chat Completions 的 reasoning_effort 模型不支持时同样按模型目录换档：mock-standard 从 low 起，none 换成 low。
func TestChatEffortFollowsModelLevels(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	h := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"chat"}`)}

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h, `{"model":"mock-standard","reasoning_effort":"none",
		"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	_ = readBody(resp)
	if sent := up.LastBody(testToken); sent["reasoning"].(map[string]any)["effort"] != "low" {
		t.Fatalf("sent body = %v", sent)
	}
	if rec := waitUsage(t, st, 1)[0]; rec.Reasoning != "low" {
		t.Fatalf("usage record = %+v", rec)
	}
}

// Anthropic Messages 流式：message_start、thinking 块、text 块、message_delta、message_stop；中途出错时补 error 事件。
func TestMessagesStream(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	h := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"cc"}`), "anthropic-version": "2023-06-01"}

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"mock-max","max_tokens":1024,"stream":true,
		"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var names []string
	var text, thinking strings.Builder
	for _, b := range strings.Split(strings.TrimSpace(readBody(resp)), "\n\n") {
		name, data, _ := strings.Cut(b, "\ndata: ")
		var e struct {
			Type  string `json:"type"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil || name != "event: "+e.Type {
			t.Fatalf("event %q: %v", b, err)
		}
		if len(names) == 0 || names[len(names)-1] != e.Type {
			names = append(names, e.Type)
		}
		text.WriteString(e.Delta.Text)
		thinking.WriteString(e.Delta.Thinking)
	}
	want := "message_start,content_block_start,content_block_delta,content_block_stop,content_block_start," +
		"content_block_delta,content_block_stop,message_delta,message_stop"
	if strings.Join(names, ",") != want || text.String() != "Hello from tok_test (mock-max)." || thinking.String() != "Let me think." {
		t.Fatalf("events %s text %q thinking %q", strings.Join(names, ","), text.String(), thinking.String())
	}

	up.Script(testToken, mockupstream.MidStreamError)
	resp = doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"mock-max","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if body := readBody(resp); !strings.Contains(body, "event: error\ndata: {\"error\":{") {
		t.Fatalf("mid-stream error body: %s", body)
	}
}

// Anthropic 入站的错误用 Messages 的格式；count_tokens 本地估算。
func TestMessagesErrorsAndCount(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importTestAccount(t, srv, testToken)
	h := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"cc"}`), "anthropic-version": "2023-06-01"}

	cases := []struct {
		path, body string
		status     int
		typ        string
	}{
		{"/v1/messages", `{"model":"mock-standard","messages":[]}`, http.StatusBadRequest, "invalid_request_error"},
		{"/v1/messages", `{"model":"mock-gone","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, http.StatusNotFound, "not_found_error"},
		{"/v1/messages/count_tokens", `{"model":"mock-standard"}`, http.StatusBadRequest, "invalid_request_error"},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, http.MethodPost, tc.path, h, tc.body)
		var e struct {
			Type  string `json:"type"`
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if resp.StatusCode != tc.status || e.Type != "error" || e.Error.Type != tc.typ {
			t.Errorf("%s %s: status %d error %+v", tc.path, tc.body, resp.StatusCode, e)
		}
	}

	resp := doReq(t, srv, http.MethodPost, "/v1/messages/count_tokens", h,
		`{"model":"mock-standard","messages":[{"role":"user","content":"hello world, count me"}]}`)
	var n struct {
		InputTokens int `json:"input_tokens"`
	}
	decode(t, resp, &n)
	if resp.StatusCode != http.StatusOK || n.InputTokens != 5 {
		t.Fatalf("count: %d %+v", resp.StatusCode, n)
	}
}
