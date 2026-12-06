package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// upstream 起一个返回给定帧的假上游，记下收到的请求头和请求体。
func upstream(t *testing.T, status int, frames ...[]byte) (*httptest.Server, *http.Header, *[]byte) {
	t.Helper()
	var gotHeader http.Header
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(frames[0])
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		for _, f := range frames {
			_, _ = w.Write(f)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &gotHeader, &gotBody
}

func ev(eventType, payload string) []byte { return EncodeEvent(eventType, []byte(payload)) }

// sse 把 SSE 文本拆成（事件名，数据）列表。
func sse(t *testing.T, raw string) [][2]string {
	t.Helper()
	var out [][2]string
	for _, chunk := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		lines := strings.SplitN(chunk, "\n", 2)
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("SSE 格式不对：%q", chunk)
		}
		out = append(out, [2]string{strings.TrimPrefix(lines[0], "event: "), strings.TrimPrefix(lines[1], "data: ")})
	}
	return out
}

func toolRequest(t *testing.T, thinking bool) *Request {
	t.Helper()
	long := "mcp__server__" + strings.Repeat("x", 60)
	body := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"go"}],
		"tools":[{"name":"` + long + `","description":"d","input_schema":{"type":"object"}}]`
	if thinking {
		body += `,"thinking":{"type":"adaptive"}`
	}
	req, err := ParseMessagesRequest([]byte(body + "}"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := BuildRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 流式：请求头和请求体是 CLI 端点的形态；思考、正文、工具调用依次成块（工具名还原），结束原因 tool_use，
// 用量取 metadataEvent 的 tokenUsage，credit 累加。
func TestGenerateStream(t *testing.T) {
	req := toolRequest(t, true)
	req.ShowThinking() // Sonnet 5.5 默认不带思考文字，这里看带文字的事件
	short := ""
	for k := range req.toolNames {
		short = k
	}
	srv, hdr, body := upstream(t, http.StatusOK,
		ev("meteringEvent", `{"unit":"credit","unitPlural":"credits","usage":0.01}`),
		ev("reasoningContentEvent", `{"text":"let me "}`),
		ev("reasoningContentEvent", `{"text":"think"}`),
		ev("reasoningContentEvent", `{"signature":"sig=="}`),
		ev("assistantResponseEvent", `{"content":"Calling "}`),
		ev("assistantResponseEvent", `{"content":"tool."}`),
		ev("toolUseEvent", `{"name":"`+short+`","toolUseId":"tooluse_1","input":"{\"a\":"}`),
		ev("toolUseEvent", `{"name":"`+short+`","toolUseId":"tooluse_1","input":"1}"}`),
		ev("toolUseEvent", `{"name":"`+short+`","toolUseId":"tooluse_1","stop":true}`),
		ev("meteringEvent", `{"unit":"credit","usage":0.02}`),
		ev("contextUsageEvent", `{"contextUsagePercentage":1.5}`),
		ev("metadataEvent", `{"tokenUsage":{"uncachedInputTokens":120,"outputTokens":30,"cacheReadInputTokens":1000,"cacheWriteInputTokens":5},"stopReason":"TOOL_USE"}`),
	)
	c := NewClient(Options{RuntimeBase: srv.URL, Version: "9.9.9"})
	cred := Credential{APIKey: "ksk_test_key_123456"}
	resp, err := c.Generate(context.Background(), "", cred, req, true)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Generate：%v %+v", err, resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	h := *hdr
	for k, want := range map[string]string{
		"Content-Type":                "application/x-amz-json-1.0",
		"X-Amz-Target":                "AmazonCodeWhispererStreamingService.GenerateAssistantResponse",
		"Authorization":               "Bearer ksk_test_key_123456",
		"Tokentype":                   "API_KEY",
		"X-Amzn-Codewhisperer-Optout": "false",
		"Amz-Sdk-Request":             "attempt=1; max=3",
	} {
		if h.Get(k) != want {
			t.Errorf("请求头 %s = %q；想要 %q", k, h.Get(k), want)
		}
	}
	if !strings.Contains(h.Get("User-Agent"), "md/appVersion-"+DefaultVersion+" app/AmazonQ-For-CLI") || !strings.Contains(h.Get("X-Amz-User-Agent"), "m/F app/AmazonQ-For-CLI") ||
		len(h.Get("Amz-Sdk-Invocation-Id")) != 36 {
		t.Errorf("UA 和调用 ID：%v", h)
	}
	if gjson.GetBytes(*body, "conversationState.currentMessage.userInputMessage.origin").String() != "KIRO_CLI" {
		t.Errorf("请求体：%s", *body)
	}

	events := sse(t, string(raw))
	var names []string
	for _, e := range events {
		names = append(names, e[0])
	}
	want := "message_start content_block_start content_block_delta content_block_delta content_block_delta content_block_stop " +
		"content_block_start content_block_delta content_block_delta content_block_stop " +
		"content_block_start content_block_delta content_block_delta content_block_stop message_delta message_stop"
	if strings.Join(names, " ") != want {
		t.Fatalf("事件顺序：\n%s\n想要：\n%s", strings.Join(names, " "), want)
	}
	if gjson.Get(events[0][1], "message.model").String() != "claude-sonnet-5-5" || !strings.HasPrefix(gjson.Get(events[0][1], "message.id").String(), "msg_01") {
		t.Errorf("message_start：%s", events[0][1])
	}
	if gjson.Get(events[1][1], "content_block.type").String() != "thinking" || gjson.Get(events[4][1], "delta.signature").String() != "sig==" {
		t.Errorf("思考块：%s %s", events[1][1], events[4][1])
	}
	tool := gjson.Get(events[10][1], "content_block")
	if tool.Get("type").String() != "tool_use" || tool.Get("id").String() != "tooluse_1" || !strings.HasPrefix(tool.Get("name").String(), "mcp__server__xxx") ||
		len(tool.Get("name").String()) != len("mcp__server__")+60 {
		t.Errorf("工具调用块（名字还原）：%s", tool)
	}
	if gjson.Get(events[12][1], "delta.partial_json").String() != "1}" {
		t.Errorf("参数分片：%s", events[12][1])
	}
	md := gjson.Parse(events[14][1])
	if md.Get("delta.stop_reason").String() != "tool_use" || md.Get("usage.input_tokens").Int() != 120 ||
		md.Get("usage.cache_read_input_tokens").Int() != 1000 || md.Get("usage.output_tokens").Int() != 30 {
		t.Errorf("message_delta：%s", md)
	}
	u := resp.StreamUsage()
	if u == nil || u.Estimated || u.Credits < 0.0299 || u.Credits > 0.0301 || u.CacheWriteTokens != 5 ||
		u.StopReason != "tool_use" || u.UpstreamStopReason != "TOOL_USE" {
		t.Errorf("用量：%+v", u)
	}
	if resp.StreamError() != nil || resp.FirstTokenAt().IsZero() || time.Since(resp.LastRead()) > time.Minute {
		t.Errorf("流的状态：%v %v", resp.StreamError(), resp.FirstTokenAt())
	}
}

// 非流式：拼出完整消息；客户端没要思考时，思考文字当正文；没有 tokenUsage 时按上下文占用百分比和本地估算。
func TestGenerateNonStream(t *testing.T) {
	req := toolRequest(t, false)
	req.SetContextWindow(1_000_000)
	srv, _, _ := upstream(t, http.StatusOK,
		ev("reasoningContentEvent", `{"text":"hmm. "}`),
		ev("reasoningContentEvent", `{"signature":"dropped"}`),
		ev("assistantResponseEvent", `{"content":"Answer."}`),
		ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`),
		ev("meteringEvent", `{"usage":0.5}`),
		ev("metadataEvent", `{"stopReason":"MAX_TOKENS"}`),
	)
	resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, false)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Generate：%v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	m := gjson.ParseBytes(raw)
	if m.Get("type").String() != "message" || m.Get("content.#").Int() != 1 || m.Get("content.0.text").String() != "hmm. Answer." ||
		m.Get("stop_reason").String() != "max_tokens" || m.Get("usage.input_tokens").Int()+m.Get("usage.output_tokens").Int() != 25000 {
		t.Fatalf("消息（上下文占用含输出，输入 = 2.5%% × 1M − 输出）：%s", raw)
	}
	if resp.Usage == nil || !resp.Usage.Estimated || resp.Usage.Credits != 0.5 || resp.Usage.OutputTokens <= 0 || resp.Usage.ContextPercent != 2.5 ||
		resp.Usage.SystemTokens != 0 || resp.Usage.StopReason != "max_tokens" || resp.Usage.UpstreamStopReason != "MAX_TOKENS" {
		t.Fatalf("用量：%+v", resp.Usage)
	}
}

// 思考块不带文字（新模型默认）：流式只有块的开始、签名和结束，非流式的思考文字为空、签名照给；省掉的文字交给 sink；
// 输出估算照样算上思考，和带文字时一样。
func TestGenerateOmitThinking(t *testing.T) {
	events := [][]byte{
		ev("reasoningContentEvent", `{"text":"let me think it over carefully"}`),
		ev("reasoningContentEvent", `{"signature":"sig=="}`),
		ev("assistantResponseEvent", `{"content":"Answer."}`),
		ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`),
	}
	run := func(stream, show bool) (string, *Usage, map[string]string) {
		t.Helper()
		req := toolRequest(t, true)
		req.SetContextWindow(1_000_000)
		if show {
			req.ShowThinking()
		}
		stored := map[string]string{}
		req.SetThinkingSink(func(sig, text string) { stored[sig] = text })
		srv, _, _ := upstream(t, http.StatusOK, events...)
		resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, stream)
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("Generate：%v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		u := resp.Usage
		if u == nil {
			u = resp.StreamUsage()
		}
		return string(raw), u, stored
	}

	raw, u, stored := run(true, false)
	if strings.Contains(raw, "thinking_delta") || strings.Contains(raw, "carefully") || !strings.Contains(raw, `"signature":"sig=="`) {
		t.Fatalf("流式不带思考文字、签名照给：%s", raw)
	}
	if stored["sig=="] != "let me think it over carefully" {
		t.Fatalf("省掉的文字应交给 sink：%v", stored)
	}
	_, shown, storedShown := run(true, true)
	if u.OutputTokens != shown.OutputTokens || len(storedShown) != 0 {
		t.Fatalf("输出估算应和带文字时一样（%d / %d），带文字时不存：%v", u.OutputTokens, shown.OutputTokens, storedShown)
	}

	raw, _, stored = run(false, false)
	m := gjson.Parse(raw)
	if m.Get("content.0.type").String() != "thinking" || m.Get("content.0.thinking").String() != "" ||
		m.Get("content.0.signature").String() != "sig==" || stored["sig=="] == "" {
		t.Fatalf("非流式思考文字为空、签名照给：%s %v", raw, stored)
	}
}

// 设了 Kiro 系统提示的大小：按上下文占用折算的输入扣掉它，回给客户端的用量也扣；最多扣到 0。
// 上游报了 tokenUsage 时不扣。
func TestGenerateSystemOverhead(t *testing.T) {
	run := func(overhead int, events ...[]byte) (gjson.Result, *Usage) {
		t.Helper()
		req := toolRequest(t, false)
		req.SetContextWindow(1_000_000)
		req.SetSystemOverhead(overhead)
		srv, _, _ := upstream(t, http.StatusOK, events...)
		resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, false)
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("Generate：%v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		return gjson.ParseBytes(raw), resp.Usage
	}
	answer := ev("assistantResponseEvent", `{"content":"Answer."}`)
	m, u := run(1890, answer, ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`))
	if u.SystemTokens != 1890 || u.InputTokens+u.OutputTokens != 25000-1890 ||
		m.Get("usage.input_tokens").Int() != u.InputTokens {
		t.Fatalf("扣除系统提示：%+v %s", u, m.Get("usage"))
	}
	if u.InputEstimate <= 0 || u.InputEstimate == u.InputTokens {
		t.Fatalf("按占用折算时应带上本地估算的输入，和折算的输入分开：%+v", u)
	}
	if _, u = run(30000, answer, ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`)); u.InputTokens != 0 || u.SystemTokens != 25000-u.OutputTokens {
		t.Fatalf("最多扣到 0：%+v", u)
	}
	_, u = run(1890, answer, ev("metadataEvent", `{"tokenUsage":{"uncachedInputTokens":120,"outputTokens":30}}`))
	if u.Estimated || u.SystemTokens != 0 || u.InputTokens != 120 || u.InputEstimate != 0 {
		t.Fatalf("上游报了用量时不扣、不带本地估算：%+v", u)
	}
}

// 流里先有内容再来错误帧：先交出已转好的内容，再返回 StreamError；非流式遇到异常帧按非 2xx 返回，
// 状态码按异常类型定，能用 ClassifyError 分类；上游非 2xx 原样返回。
func TestGenerateErrors(t *testing.T) {
	req := toolRequest(t, false)
	srv, _, _ := upstream(t, http.StatusOK,
		ev("assistantResponseEvent", `{"content":"partial"}`),
		EncodeException("ThrottlingException", []byte(`{"message":"Too many requests, please wait before trying again.","reason":"USER_REQUEST_RATE_EXCEEDED"}`)),
	)
	c := NewClient(Options{RuntimeBase: srv.URL})
	resp, err := c.Generate(context.Background(), "", Credential{APIKey: "k"}, req, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	var se *StreamError
	if !errors.As(err, &se) || se.Kind != KindRateLimit || se.Status != http.StatusTooManyRequests || !strings.Contains(string(raw), "partial") {
		t.Fatalf("流内错误：%v %q", err, raw)
	}
	if resp.StreamError() != se || resp.StreamUsage() != nil {
		t.Fatal("StreamError 应返回同一个错误，出错时没有用量")
	}

	srv2, _, _ := upstream(t, http.StatusOK, EncodeException("ValidationException", []byte(`{"message":"Improperly formed request."}`)))
	resp, err = NewClient(Options{RuntimeBase: srv2.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, false)
	if err != nil || resp.Status != http.StatusBadRequest {
		t.Fatalf("非流式异常帧：%v %+v", err, resp)
	}
	raw, _ = io.ReadAll(resp.Body)
	if ue := ClassifyError(resp.Status, resp.Header, raw, time.Now()); ue.Kind != KindClientError || ue.Type != "ValidationException" {
		t.Fatalf("分类：%+v", ue)
	}

	srv3, _, _ := upstream(t, http.StatusForbidden, []byte(`{"message":"The bearer token included in the request is invalid."}`))
	resp, err = NewClient(Options{RuntimeBase: srv3.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, true)
	if err != nil || resp.Status != http.StatusForbidden {
		t.Fatalf("非 2xx：%v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	if ue := ClassifyError(resp.Status, resp.Header, raw, time.Now()); ue.Kind != KindUnauthorized {
		t.Fatalf("分类：%+v", ue)
	}

	// 输出到上限的异常不是错误：按 max_tokens 结束。
	srv4, _, _ := upstream(t, http.StatusOK, ev("assistantResponseEvent", `{"content":"long"}`), EncodeException("ContentLengthExceededException", []byte(`{}`)))
	resp, _ = NewClient(Options{RuntimeBase: srv4.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, false)
	raw, _ = io.ReadAll(resp.Body)
	if gjson.GetBytes(raw, "stop_reason").String() != "max_tokens" || resp.Usage.StopReason != "max_tokens" || resp.Usage.UpstreamStopReason != "" {
		t.Fatalf("ContentLengthExceededException：%s %+v", raw, resp.Usage)
	}
}

// 上游第一帧就是错误时，流里什么都没交出，调用方还能换号重试。
func TestGenerateStreamErrorBeforeContent(t *testing.T) {
	srv, _, _ := upstream(t, http.StatusOK,
		ev("meteringEvent", `{"usage":0}`),
		encodeFrame([][2]string{{":message-type", "error"}, {":error-code", "InternalError"}, {":error-message", "boom"}}, nil),
	)
	resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, toolRequest(t, false), true)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, err = io.Copy(&buf, resp.Body)
	var se *StreamError
	if !errors.As(err, &se) || buf.Len() != 0 || se.Reason != "InternalError" || se.Message != "boom" {
		t.Fatalf("应什么都没交出就返回错误：%v %q", err, buf.String())
	}
}

// 上游内容过滤（CONTENT_FILTERED）按拒答结束，用量里记下回给客户端的和上游原始的结束原因。
func TestGenerateRefusal(t *testing.T) {
	srv, _, _ := upstream(t, http.StatusOK,
		ev("assistantResponseEvent", `{"content":"I can't"}`),
		ev("metadataEvent", `{"stopReason":"CONTENT_FILTERED"}`),
	)
	resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, toolRequest(t, false), false)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Generate：%v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	if gjson.GetBytes(raw, "stop_reason").String() != "refusal" || resp.Usage.StopReason != "refusal" || resp.Usage.UpstreamStopReason != "CONTENT_FILTERED" {
		t.Fatalf("拒答：%s %+v", raw, resp.Usage)
	}
}

// 流正常结束但没有内容：仍发完整的事件序列。
func TestGenerateEmptyStream(t *testing.T) {
	srv, _, _ := upstream(t, http.StatusOK, ev("metadataEvent", `{"stopReason":"END_TURN"}`))
	resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, toolRequest(t, false), true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	var names []string
	for _, e := range sse(t, string(raw)) {
		names = append(names, e[0])
		if e[0] == "message_delta" {
			var d struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			}
			_ = json.Unmarshal([]byte(e[1]), &d)
			if d.Delta.StopReason != "end_turn" {
				t.Fatalf("结束原因：%s", e[1])
			}
		}
	}
	if strings.Join(names, " ") != "message_start message_delta message_stop" {
		t.Fatalf("事件：%v", names)
	}
}

// 模拟的提示缓存按占比拆输入：三项相加等于总量，1 小时档含在写入里；有输入时普通输入至少留 1；
// 回给客户端的用量带 cache_creation 的分档。
func TestCacheSharesSplit(t *testing.T) {
	cases := []struct {
		s                           CacheShares
		total                       int64
		input, read, write, write1h int64
	}{
		{CacheShares{On: true, Read: 0.6, Write: 0.3, Write1h: 0.1}, 1000, 0, 600, 400, 100},
		{CacheShares{On: true, Read: 0.5, Write: 0.25}, 1000, 250, 500, 250, 0},
		{CacheShares{On: true, Read: 1}, 1000, 1, 999, 0, 0},
		{CacheShares{On: true}, 1000, 1000, 0, 0, 0},
		{CacheShares{On: true, Read: 0.5}, 0, 0, 0, 0, 0},
	}
	cases[0].input = 1 // 0.6+0.3+0.1 = 1：普通输入从 5 分钟写入里挪 1 个
	cases[0].write = 399
	for _, c := range cases {
		in, r, w, w1 := c.s.split(c.total)
		if in != c.input || r != c.read || w != c.write || w1 != c.write1h || (c.total > 0 && in+r+w != c.total) {
			t.Errorf("%+v 拆 %d：%d %d %d %d", c.s, c.total, in, r, w, w1)
		}
	}

	req := toolRequest(t, false)
	req.SetContextWindow(1_000_000)
	req.SetCacheShares(CacheShares{On: true, Read: 0.5, Write: 0.2, Write1h: 0.1})
	srv, _, _ := upstream(t, http.StatusOK,
		ev("assistantResponseEvent", `{"content":"Answer."}`),
		ev("contextUsageEvent", `{"contextUsagePercentage":2.5}`),
	)
	resp, err := NewClient(Options{RuntimeBase: srv.URL}).Generate(context.Background(), "", Credential{APIKey: "k"}, req, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	u := gjson.GetBytes(raw, "usage")
	if !resp.Usage.CacheSimulated || u.Get("cache_read_input_tokens").Int() == 0 ||
		u.Get("cache_creation.ephemeral_1h_input_tokens").Int()+u.Get("cache_creation.ephemeral_5m_input_tokens").Int() !=
			u.Get("cache_creation_input_tokens").Int() {
		t.Fatalf("用量：%s", u)
	}
}

// 流式记两次读到上游数据之间的最长间隔（含最后一帧到流结束），非流式为 0。
func TestGenerateMaxGap(t *testing.T) {
	const pause = 120 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		for i, f := range [][]byte{
			ev("assistantResponseEvent", `{"content":"Hi"}`),
			ev("assistantResponseEvent", `{"content":" there"}`),
			ev("metadataEvent", `{"tokenUsage":{"uncachedInputTokens":1,"outputTokens":2},"stopReason":"END_TURN"}`),
		} {
			if i == 1 {
				time.Sleep(pause) // 第一个正文之后上游停一会儿，像在思考
			}
			_, _ = w.Write(f)
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	c := NewClient(Options{RuntimeBase: srv.URL, Version: "9.9.9"})
	req, err := ParseMessagesRequest([]byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	built, err := BuildRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Generate(context.Background(), "", Credential{APIKey: "ksk_test_key_123456"}, built, true)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Generate：%v %+v", err, resp)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if gap := resp.MaxGap(); gap < pause || gap > pause+2*time.Second {
		t.Fatalf("最长间隔 %s，想要约 %s", gap, pause)
	}
	if (&Response{}).MaxGap() != 0 {
		t.Fatal("非流式的最长间隔应为 0")
	}
}
