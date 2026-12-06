package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ResponsesStreamer 把 Messages 响应转成 Responses 接口的输出条目，一个内容块对应一个条目：思考 → reasoning（文字放
// summary，签名放 encrypted_content），正文 → message，工具调用 → function_call 或 custom_tool_call。流式时按官方顺序
// 发事件：response.created、response.in_progress，每个条目 output_item.added、增量、output_item.done，最后
// response.completed（到输出上限、拒答时是 response.incomplete，上游中途出错是 response.failed）。
// 非流式（w 为 nil）不发事件，只拼条目，见 ConvertResponsesResponse。
type ResponsesStreamer struct {
	w       io.Writer
	req     *ResponsesRequest
	id      string
	created int64
	seq     int

	output []any
	// cur 是当前内容块对应的条目（Messages 的内容块一个接一个，不交错）。
	cur      *outputItem
	stop     string
	usage    messagesUsage
	started  bool
	finished bool
	// err 是写客户端失败的错误，之后不再写。
	err error
}

// outputItem 是正在输出的条目。思考和正文等到有文字时才发 output_item.added，空块不出条目。
type outputItem struct {
	kind   string // reasoning、message、function_call、custom_tool_call；空的是不输出的块
	index  int
	id     string
	opened bool
	text   strings.Builder // 思考文字、正文，或工具输入的 JSON
	sig    string          // 思考签名，或 redactedPrefix 加 redacted 内容
	// partOpen 是已经发了 summary 或 content 的 part.added。
	partOpen bool
	// tool 是工具调用条目（output_item.added 时的样子）。
	tool map[string]any
}

// NewResponsesStreamer 创建转换器。w 每次写一整个 SSE 事件，要自己负责 flush（见 server 包的 sseWriter）。
func NewResponsesStreamer(w io.Writer, req *ResponsesRequest) *ResponsesStreamer {
	return &ResponsesStreamer{w: w, req: req, id: "resp_" + randomString(32), created: time.Now().Unix()}
}

// ConvertResponsesResponse 把非流式 Messages 响应转成 Responses 的响应对象。
func ConvertResponsesResponse(raw []byte, req *ResponsesRequest) ([]byte, error) {
	var m messagesResponse
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	s := NewResponsesStreamer(nil, req)
	for _, b := range m.Content {
		s.blockStart(b.Type, b.ID, b.Name, b.Data)
		switch b.Type {
		case "text":
			s.messageDelta(b.Text)
		case "thinking":
			s.reasoningDelta(b.Thinking)
			s.cur.sig = b.Signature
		case "tool_use":
			s.toolDelta(compactArgs(b.Input))
		}
		s.closeItem()
	}
	s.stop, s.usage = m.StopReason, m.Usage
	status, details := s.outcome()
	return json.Marshal(s.response(status, details, nil, true))
}

// Err 返回写客户端时的错误（客户端断开等）。
func (s *ResponsesStreamer) Err() error { return s.err }

// Chunk 处理一个 Messages 流式事件（SSE data 的内容）。用量取 message_delta 里的（最终的）。
func (s *ResponsesStreamer) Chunk(raw []byte) {
	var ev streamEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		s.start()
	case "content_block_start":
		s.start()
		b := ev.ContentBlock
		s.blockStart(b.Type, b.ID, b.Name, b.Data)
	case "content_block_delta":
		s.start()
		switch d := ev.Delta; d.Type {
		case "text_delta":
			s.messageDelta(d.Text)
		case "thinking_delta":
			s.reasoningDelta(d.Thinking)
		case "signature_delta":
			if s.cur != nil && s.cur.kind == "reasoning" {
				s.cur.sig += d.Signature
			}
		case "input_json_delta":
			s.toolDelta(d.PartialJSON)
		}
	case "content_block_stop":
		s.closeItem()
	case "message_delta":
		if ev.Delta.StopReason != "" {
			s.stop = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			s.usage = *ev.Usage
		}
	}
}

// Finish 结束流：关掉正在输出的条目，发 response.completed（或 response.incomplete）。
func (s *ResponsesStreamer) Finish() {
	if s.finished {
		return
	}
	s.start()
	s.closeItem()
	s.finished = true
	status, details := s.outcome()
	typ := "response.completed"
	if status == "incomplete" {
		typ = "response.incomplete"
	}
	s.emit(typ, map[string]any{"response": s.response(status, details, nil, true)})
}

// Error 在流里发 response.failed（流已经开始，状态码改不了了），之后不再输出。
func (s *ResponsesStreamer) Error(status int, message string) {
	if s.finished {
		return
	}
	s.start()
	s.closeItem()
	s.finished = true
	failure := map[string]any{"code": failedCode(status), "message": message}
	s.emit("response.failed", map[string]any{"response": s.response("failed", nil, failure, true)})
}

// failedCode 是 response.failed 里的错误码（Codex 按它决定是否重试：rate_limit_exceeded、server_error 会重试）。
func failedCode(status int) string {
	switch {
	case status == 429:
		return "rate_limit_exceeded"
	case status >= 400 && status < 500:
		return "invalid_prompt"
	}
	return "server_error"
}

// outcome 按 stop_reason 给出响应状态：到输出上限（含上下文用完）、拒答是 incomplete，其余 completed。
func (s *ResponsesStreamer) outcome() (string, map[string]any) {
	switch finishReason(s.stop) {
	case "length":
		return "incomplete", map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		return "incomplete", map[string]any{"reason": "content_filter"}
	}
	return "completed", nil
}

// response 构造响应对象。final 为假时（response.created、response.in_progress）输出为空、没有用量。
func (s *ResponsesStreamer) response(status string, incomplete, failure map[string]any, final bool) map[string]any {
	r := map[string]any{
		"id": s.id, "object": "response", "created_at": s.created, "status": status, "background": false,
		"error": failure, "incomplete_details": incomplete, "model": s.req.Model, "output": []any{},
		"previous_response_id": nil, "store": false, "usage": nil,
	}
	for k, v := range s.req.Echo {
		r[k] = v
	}
	if final {
		if len(s.output) > 0 {
			r["output"] = s.output
		}
		r["usage"] = responsesUsage(s.usage)
	}
	return r
}

// responsesUsage 是 Responses 的用量：input_tokens 含缓存读写，cached_tokens 是缓存读；output_tokens 含思考。
// 上游不单报思考的 token，reasoning_tokens 给 0（官方结构里这个字段必有）。
func responsesUsage(u messagesUsage) map[string]any {
	c := usageFrom(u)
	return map[string]any{
		"input_tokens":          c.PromptTokens,
		"input_tokens_details":  map[string]any{"cached_tokens": c.PromptTokensDetails.CachedTokens},
		"output_tokens":         c.CompletionTokens,
		"output_tokens_details": map[string]any{"reasoning_tokens": 0},
		"total_tokens":          c.TotalTokens,
	}
}

// start 发 response.created 和 response.in_progress。
func (s *ResponsesStreamer) start() {
	if s.started {
		return
	}
	s.started = true
	r := s.response("in_progress", nil, nil, false)
	s.emit("response.created", map[string]any{"response": r})
	s.emit("response.in_progress", map[string]any{"response": r})
}

// blockStart 开始一个内容块：先结束上一个条目，按块的类型准备新条目。工具调用马上发 output_item.added；
// 思考、正文等有文字再发；其它块（如服务端工具）不输出。
func (s *ResponsesStreamer) blockStart(typ, id, name, data string) {
	s.closeItem()
	switch typ {
	case "text":
		s.cur = &outputItem{kind: "message"}
	case "thinking":
		s.cur = &outputItem{kind: "reasoning"}
	case "redacted_thinking":
		s.cur = &outputItem{kind: "reasoning", sig: redactedPrefix + data}
	case "tool_use":
		s.toolStart(id, name)
	default:
		s.cur = &outputItem{}
	}
}

// open 发条目的 output_item.added。
func (s *ResponsesStreamer) open(it *outputItem, item map[string]any) {
	it.opened = true
	it.index = len(s.output)
	s.emit("response.output_item.added", map[string]any{"output_index": it.index, "item": item})
}

// switchTo 确保当前条目是 kind 类型（Chunk 收到不在块里的增量时补一个）。
func (s *ResponsesStreamer) switchTo(kind string) *outputItem {
	if s.cur == nil || s.cur.kind != kind {
		s.closeItem()
		s.cur = &outputItem{kind: kind}
	}
	return s.cur
}

func (s *ResponsesStreamer) reasoningDelta(text string) {
	if text == "" {
		return
	}
	it := s.switchTo("reasoning")
	if !it.opened {
		it.id = "rs_" + randomString(32)
		s.open(it, map[string]any{"id": it.id, "type": "reasoning", "summary": []any{}})
	}
	if !it.partOpen {
		it.partOpen = true
		s.emit("response.reasoning_summary_part.added", map[string]any{"item_id": it.id, "output_index": it.index,
			"summary_index": 0, "part": map[string]any{"type": "summary_text", "text": ""}})
	}
	it.text.WriteString(text)
	s.emit("response.reasoning_summary_text.delta", map[string]any{"item_id": it.id, "output_index": it.index,
		"summary_index": 0, "delta": text})
}

func (s *ResponsesStreamer) messageDelta(text string) {
	if text == "" {
		return
	}
	it := s.switchTo("message")
	if !it.opened {
		it.id = "msg_" + randomString(32)
		s.open(it, map[string]any{"id": it.id, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}})
	}
	if !it.partOpen {
		it.partOpen = true
		s.emit("response.content_part.added", map[string]any{"item_id": it.id, "output_index": it.index,
			"content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	}
	it.text.WriteString(text)
	s.emit("response.output_text.delta", map[string]any{"item_id": it.id, "output_index": it.index,
		"content_index": 0, "delta": text, "logprobs": []any{}})
}

// toolStart 开始一个工具调用：客户端声明的自定义工具是 custom_tool_call（输入攒齐后从 {"input": 文本} 里取），
// 其余是 function_call（参数增量照发）；命名空间工具的名字拆回命名空间和函数名。
func (s *ResponsesStreamer) toolStart(callID, name string) {
	ref, known := s.req.Tools[name]
	if known {
		name = ref.Name
	}
	item := map[string]any{"call_id": callID, "name": name, "status": "in_progress"}
	if ref.Namespace != "" {
		item["namespace"] = ref.Namespace
	}
	it := &outputItem{kind: "function_call", tool: item}
	if ref.Custom {
		it.kind, it.id = "custom_tool_call", "ctc_"+randomString(32)
		item["type"], item["input"] = "custom_tool_call", ""
	} else {
		it.id = "fc_" + randomString(32)
		item["type"], item["arguments"] = "function_call", ""
	}
	item["id"] = it.id
	s.cur = it
	s.open(it, item)
}

func (s *ResponsesStreamer) toolDelta(partial string) {
	it := s.cur
	if it == nil || it.tool == nil || partial == "" {
		return
	}
	it.text.WriteString(partial)
	if it.kind == "function_call" {
		s.emit("response.function_call_arguments.delta", map[string]any{"item_id": it.id, "output_index": it.index, "delta": partial})
	}
}

// closeItem 结束当前条目：发各自的 done 事件和 output_item.done，条目进 output。没有文字的思考只在客户端要了签名、
// 又有签名时出条目（只带 encrypted_content，下一轮传回）。
func (s *ResponsesStreamer) closeItem() {
	it := s.cur
	if it == nil {
		return
	}
	s.cur = nil
	text := it.text.String()
	var item map[string]any
	switch it.kind {
	case "reasoning":
		withSig := s.req.EncryptedReasoning && it.sig != ""
		if !it.opened {
			if !withSig {
				return
			}
			it.id = "rs_" + randomString(32)
			s.open(it, map[string]any{"id": it.id, "type": "reasoning", "summary": []any{}})
		}
		summary := []any{}
		if it.partOpen {
			part := map[string]any{"type": "summary_text", "text": text}
			s.emit("response.reasoning_summary_text.done", map[string]any{"item_id": it.id, "output_index": it.index,
				"summary_index": 0, "text": text})
			s.emit("response.reasoning_summary_part.done", map[string]any{"item_id": it.id, "output_index": it.index,
				"summary_index": 0, "part": part})
			summary = append(summary, part)
		}
		item = map[string]any{"id": it.id, "type": "reasoning", "summary": summary}
		if withSig {
			item["encrypted_content"] = it.sig
		}
	case "message":
		if !it.opened {
			return
		}
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}
		s.emit("response.output_text.done", map[string]any{"item_id": it.id, "output_index": it.index,
			"content_index": 0, "text": text, "logprobs": []any{}})
		s.emit("response.content_part.done", map[string]any{"item_id": it.id, "output_index": it.index,
			"content_index": 0, "part": part})
		item = map[string]any{"id": it.id, "type": "message", "status": "completed", "role": "assistant", "content": []any{part}}
	case "function_call":
		args := text
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		s.emit("response.function_call_arguments.done", map[string]any{"item_id": it.id, "output_index": it.index,
			"name": it.tool["name"], "arguments": args})
		item = it.tool
		item["arguments"], item["status"] = args, "completed"
	case "custom_tool_call":
		input := customInput(text)
		s.emit("response.custom_tool_call_input.delta", map[string]any{"item_id": it.id, "output_index": it.index, "delta": input})
		s.emit("response.custom_tool_call_input.done", map[string]any{"item_id": it.id, "output_index": it.index, "input": input})
		item = it.tool
		item["input"], item["status"] = input, "completed"
	default:
		return
	}
	s.emit("response.output_item.done", map[string]any{"output_index": it.index, "item": item})
	s.output = append(s.output, item)
}

// customInput 取自定义工具调用的输入文本（{"input": 文本}）；模型没按约定给时原样用参数 JSON。
func customInput(args string) string {
	var v struct {
		Input *string `json:"input"`
	}
	if json.Unmarshal([]byte(args), &v) == nil && v.Input != nil {
		return *v.Input
	}
	return args
}

// emit 发一个事件（带 type 和递增的 sequence_number）；非流式时不发。
func (s *ResponsesStreamer) emit(typ string, data map[string]any) {
	if s.w == nil || s.err != nil {
		return
	}
	data["type"] = typ
	data["sequence_number"] = s.seq
	s.seq++
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", typ, raw); err != nil {
		s.err = err
	}
}
