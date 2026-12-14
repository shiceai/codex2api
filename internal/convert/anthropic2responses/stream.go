package anthropic2responses

import (
	"fmt"
	"io"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/convert"
)

// Streamer 把 Responses 的流式事件转成 Messages 的流式事件：message_start，每个输出项一个内容块（思考是 thinking 块，
// 结束时补签名；正文是 text 块；工具调用是 tool_use 块，参数按 input_json_delta 逐段发），最后 message_delta（结束原因
// 和用量）和 message_stop。上游的输出项是一个接一个的，同时只开着一个块。
type Streamer struct {
	w  io.Writer
	c  *Converted
	id string

	started  bool
	finished bool
	next     int // 下一个块的序号
	open     *blockState
	toolUse  bool
	searches int64 // 结束了的输出项里联网搜索的次数
	err      error
}

// blockState 是开着的内容块：所属输出项、种类、发过增量没有。
type blockState struct {
	item  string
	kind  string // thinking、text、tool_use
	index int
	delta bool
}

// NewStreamer 创建转换器。w 每次写一整块 SSE（flush 由调用方负责）。
func (c *Converted) NewStreamer(w io.Writer) *Streamer {
	return &Streamer{w: w, c: c, id: convert.NewID("msg_")}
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
		s.start()
	case "response.output_item.added":
		if ev.Item == nil {
			return
		}
		switch ev.Item.Type {
		case "reasoning":
			if s.c.Thinking {
				s.openBlock(ev.Item.ID, "thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
			}
		case "function_call":
			s.openTool(ev.Item)
		}
	case "response.reasoning_summary_part.added":
		if b := s.thinkingBlock(ev.ItemID); b != nil && b.delta {
			s.blockDelta(b, map[string]any{"type": "thinking_delta", "thinking": "\n\n"})
		}
	case "response.reasoning_summary_text.delta":
		if b := s.thinkingBlock(ev.ItemID); b != nil && ev.Delta != "" {
			s.blockDelta(b, map[string]any{"type": "thinking_delta", "thinking": ev.Delta})
		}
	case "response.output_text.delta", "response.refusal.delta":
		if ev.Delta != "" {
			b := s.open
			if b == nil || b.item != ev.ItemID || b.kind != "text" {
				b = s.openBlock(ev.ItemID, "text", map[string]any{"type": "text", "text": ""})
			}
			s.blockDelta(b, map[string]any{"type": "text_delta", "text": ev.Delta})
		}
	case "response.function_call_arguments.delta":
		if b := s.open; b != nil && b.item == ev.ItemID && b.kind == "tool_use" && ev.Delta != "" {
			s.blockDelta(b, map[string]any{"type": "input_json_delta", "partial_json": ev.Delta})
		}
	case "response.output_item.done":
		if ev.Item != nil {
			if ev.Item.IsWebSearch() {
				s.searches++
			}
			s.itemDone(ev.Item)
		}
	case "response.completed", "response.incomplete":
		if ev.Response != nil {
			s.finish(ev.Response)
		}
	}
}

// itemDone 结束一个输出项的块，补上没随增量发过的内容：思考的签名（和没发过的摘要）、工具调用的参数、正文。
func (s *Streamer) itemDone(it *convert.Item) {
	switch it.Type {
	case "reasoning":
		if !s.c.Thinking {
			return
		}
		text := summaryText(it.Summary)
		b := s.open
		if b == nil || b.item != it.ID || b.kind != "thinking" {
			if text == "" && it.EncryptedContent == "" {
				return
			}
			b = s.openBlock(it.ID, "thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
		}
		if !b.delta && text != "" {
			s.blockDelta(b, map[string]any{"type": "thinking_delta", "thinking": text})
		}
		if it.EncryptedContent != "" {
			s.blockDelta(b, map[string]any{"type": "signature_delta", "signature": it.EncryptedContent})
		}
		s.closeBlock()
	case "message":
		if b := s.open; b != nil && b.item == it.ID && b.kind == "text" {
			s.closeBlock()
			return
		}
		var text string
		for _, p := range it.Content {
			text += p.Text + p.Refusal
		}
		if text != "" {
			b := s.openBlock(it.ID, "text", map[string]any{"type": "text", "text": ""})
			s.blockDelta(b, map[string]any{"type": "text_delta", "text": text})
			s.closeBlock()
		}
	case "function_call":
		b := s.open
		if b == nil || b.item != it.ID || b.kind != "tool_use" {
			b = s.openTool(it)
		}
		if !b.delta && it.Arguments != "" {
			s.blockDelta(b, map[string]any{"type": "input_json_delta", "partial_json": it.Arguments})
		}
		s.closeBlock()
	}
}

func (s *Streamer) openTool(it *convert.Item) *blockState {
	s.toolUse = true
	return s.openBlock(it.ID, "tool_use", map[string]any{"type": "tool_use", "id": it.CallID,
		"name": s.c.originalName(it.Name), "input": map[string]any{}})
}

// thinkingBlock 返回这个输出项开着的 thinking 块，客户端没要思考或没开着时为 nil。思考摘要的增量没有先收到
// output_item.added 时补开一个。
func (s *Streamer) thinkingBlock(item string) *blockState {
	if !s.c.Thinking {
		return nil
	}
	if b := s.open; b != nil && b.item == item && b.kind == "thinking" {
		return b
	}
	return s.openBlock(item, "thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
}

// openBlock 关掉开着的块，开一个新块。
func (s *Streamer) openBlock(item, kind string, block map[string]any) *blockState {
	s.start()
	s.closeBlock()
	b := &blockState{item: item, kind: kind, index: s.next}
	s.next++
	s.open = b
	s.event("content_block_start", map[string]any{"type": "content_block_start", "index": b.index, "content_block": block})
	return b
}

func (s *Streamer) blockDelta(b *blockState, delta map[string]any) {
	b.delta = true
	s.event("content_block_delta", map[string]any{"type": "content_block_delta", "index": b.index, "delta": delta})
}

func (s *Streamer) closeBlock() {
	if s.open == nil {
		return
	}
	s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.open.index})
	s.open = nil
}

// start 发出 message_start，只发一次。用量要到结束时才知道，这里先填 0，message_delta 里给全。
func (s *Streamer) start() {
	if s.started {
		return
	}
	s.started = true
	s.event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": s.id, "type": "message", "role": "assistant", "model": s.c.Model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0}}})
}

// finish 关掉开着的块，发出 message_delta（结束原因和用量）和 message_stop。联网搜索的次数按流里结束了的输出项数，
// 没有时按最终响应的 output 数（同用量记的次数）。
func (s *Streamer) finish(resp *convert.Response) {
	s.start()
	s.closeBlock()
	searches := s.searches
	if searches == 0 {
		searches = convert.WebSearches(resp.Output)
	}
	s.event("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stopReason(resp, s.toolUse), "stop_sequence": nil}, "usage": usage(resp.Usage, searches)})
	s.event("message_stop", map[string]any{"type": "message_stop"})
	s.finished = true
}

// Finish 在流正常结束时调用。Messages 的流没有结束标记，message_stop 已在 finish 里发过。
func (s *Streamer) Finish() {}

// Error 在流中途出错时调用（状态码已经发出去了）：写一个 error 事件。Messages 的错误没有错误代码字段，code 不用。
func (s *Streamer) Error(status int, _, message string) {
	s.event("error", anthropic.ErrorBody(status, message))
}

func (s *Streamer) event(name string, v any) {
	if s.err != nil {
		return
	}
	_, s.err = s.w.Write(fmt.Appendf(nil, "event: %s\ndata: %s\n\n", name, convert.Marshal(v)))
}
