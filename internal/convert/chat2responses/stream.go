package chat2responses

import (
	"fmt"
	"io"
	"time"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/openai"
)

// Streamer 把 Responses 的流式事件转成 chat.completion.chunk：第一块带 role，之后是 content、reasoning_content、
// refusal、tool_calls 的增量，最后一块带 finish_reason；客户端要了用量（stream_options.include_usage）时再发一块
// choices 为空的用量；流结束时是 data: [DONE]。
type Streamer struct {
	w            io.Writer
	model        string
	includeUsage bool
	id           string
	created      int64

	started   bool // 发过带 role 的第一块
	finished  bool // 发过带 finish_reason 的一块
	reasoning bool // 发过思考摘要（下一段摘要前补空行）
	tools     map[string]*toolState
	nTools    int
	err       error
}

// toolState 是一个工具调用：在 tool_calls 里的 index，发过参数没有。
type toolState struct {
	index int
	args  bool
}

// NewStreamer 创建转换器。w 每次写一整块 SSE（flush 由调用方负责），model 是客户端请求的模型名。
func NewStreamer(w io.Writer, model string, includeUsage bool) *Streamer {
	return &Streamer{w: w, model: model, includeUsage: includeUsage, id: convert.NewID("chatcmpl-"),
		created: time.Now().Unix(), tools: map[string]*toolState{}}
}

// Err 返回写客户端时的错误（客户端断开等），之后不再写。
func (s *Streamer) Err() error { return s.err }

// Event 处理一个 Responses 流式事件（SSE data 的内容）。
func (s *Streamer) Event(data []byte) {
	ev, err := convert.ParseEvent(data)
	if err != nil || s.err != nil || s.finished {
		return
	}
	switch ev.Type {
	case "response.created":
		if ev.Response != nil && ev.Response.CreatedAt > 0 {
			s.created = ev.Response.CreatedAt
		}
		s.start()
	case "response.output_text.delta":
		s.delta(map[string]any{"content": ev.Delta})
	case "response.refusal.delta":
		s.delta(map[string]any{"refusal": ev.Delta})
	case "response.reasoning_summary_part.added":
		if s.reasoning {
			s.delta(map[string]any{"reasoning_content": "\n\n"})
		}
	case "response.reasoning_summary_text.delta":
		if ev.Delta != "" {
			s.reasoning = true
			s.delta(map[string]any{"reasoning_content": ev.Delta})
		}
	case "response.output_item.added":
		if ev.Item != nil {
			s.toolStart(ev.Item)
		}
	case "response.function_call_arguments.delta":
		if t := s.tools[ev.ItemID]; t != nil && ev.Delta != "" {
			t.args = true
			s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": t.index,
				"function": map[string]any{"arguments": ev.Delta}}}})
		}
	case "response.custom_tool_call_input.delta":
		if t := s.tools[ev.ItemID]; t != nil && ev.Delta != "" {
			t.args = true
			s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": t.index,
				"custom": map[string]any{"input": ev.Delta}}}})
		}
	case "response.output_item.done":
		if ev.Item != nil {
			s.toolDone(ev.Item)
		}
	case "response.completed", "response.incomplete":
		if ev.Response != nil {
			s.finish(ev.Response)
		}
	}
}

// toolStart 在工具调用开始时发出它的 id、类型和名字。
func (s *Streamer) toolStart(it *convert.Item) {
	var call map[string]any
	switch it.Type {
	case "function_call":
		call = map[string]any{"id": it.CallID, "type": "function", "function": map[string]any{"name": it.Name, "arguments": ""}}
	case "custom_tool_call":
		call = map[string]any{"id": it.CallID, "type": "custom", "custom": map[string]any{"name": it.Name, "input": ""}}
	default:
		return
	}
	if _, ok := s.tools[it.ID]; ok {
		return
	}
	t := &toolState{index: s.nTools}
	s.nTools++
	s.tools[it.ID] = t
	call["index"] = t.index
	s.delta(map[string]any{"tool_calls": []any{call}})
}

// toolDone 在工具调用结束时补上没发过的部分：没收到开始事件的整个补发，没收到参数增量的补发参数。
func (s *Streamer) toolDone(it *convert.Item) {
	if it.Type != "function_call" && it.Type != "custom_tool_call" {
		return
	}
	s.toolStart(it)
	t := s.tools[it.ID]
	if t == nil || t.args {
		return
	}
	t.args = true
	switch {
	case it.Type == "function_call" && it.Arguments != "":
		s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": t.index,
			"function": map[string]any{"arguments": it.Arguments}}}})
	case it.Type == "custom_tool_call" && it.Input != "":
		s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": t.index,
			"custom": map[string]any{"input": it.Input}}}})
	}
}

// finish 发出带 finish_reason 的一块，要了用量时再发一块用量。
func (s *Streamer) finish(resp *convert.Response) {
	s.start()
	s.chunk(map[string]any{}, finishReason(resp, s.nTools > 0))
	s.finished = true
	if s.includeUsage && resp.Usage != nil {
		s.write(map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
			"choices": []any{}, "usage": usage(resp.Usage)})
	}
}

// Finish 在流正常结束时调用：写 data: [DONE]。
func (s *Streamer) Finish() {
	s.writeRaw([]byte("data: [DONE]\n\n"))
}

// Error 在流中途出错时调用（状态码已经发出去了）：写一个错误块（code 是上游给的错误代码，为空时不带），
// 再写 data: [DONE]。
func (s *Streamer) Error(status int, code, message string) {
	s.write(openai.ErrorBodyCode(status, message, code))
	s.writeRaw([]byte("data: [DONE]\n\n"))
}

// start 发出第一块（role），只发一次。
func (s *Streamer) start() {
	if s.started {
		return
	}
	s.started = true
	s.chunk(map[string]any{"role": "assistant", "content": ""}, "")
}

func (s *Streamer) delta(d map[string]any) {
	s.start()
	s.chunk(d, "")
}

func (s *Streamer) chunk(delta map[string]any, finish string) {
	choice := map[string]any{"index": 0, "delta": delta, "finish_reason": nil}
	if finish != "" {
		choice["finish_reason"] = finish
	}
	s.write(map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []any{choice}})
}

func (s *Streamer) write(v any) {
	s.writeRaw(fmt.Appendf(nil, "data: %s\n\n", convert.Marshal(v)))
}

func (s *Streamer) writeRaw(p []byte) {
	if s.err != nil {
		return
	}
	_, s.err = s.w.Write(p)
}
