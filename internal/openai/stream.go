package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// Streamer 把 Messages 流式响应的事件转成 chat.completion.chunk：第一块带 role，之后是 content、reasoning_content、
// tool_calls 的增量，最后一块带 finish_reason；客户端要了用量（stream_options.include_usage）时再发一块 choices 为空的
// 用量；最后是 data: [DONE]。
type Streamer struct {
	w            io.Writer
	model        string
	includeUsage bool
	id           string
	created      int64

	started  bool
	finished bool
	// tools 是 Messages 的块序号 → tool_calls 的 index。
	tools map[int]int
	stop  string
	usage messagesUsage
	// err 是写客户端失败的错误，之后不再写。
	err error
}

// NewStreamer 创建转换器。w 每次写一整块 SSE，要自己负责 flush（见 server 包的 sseWriter）。
func NewStreamer(w io.Writer, model string, includeUsage bool) *Streamer {
	return &Streamer{w: w, model: model, includeUsage: includeUsage, id: NewCompletionID(),
		created: time.Now().Unix(), tools: map[int]int{}}
}

// Err 返回写客户端时的错误（客户端断开等）。
func (s *Streamer) Err() error { return s.err }

// streamEvent 是 Messages 流式事件（SSE data 的内容）里用到的字段。
type streamEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Data string `json:"data"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *messagesUsage `json:"usage"`
}

// Chunk 处理一个 Messages 流式事件（SSE data 的内容）。用量取 message_delta 里的（最终的），message_start 里的是估算。
func (s *Streamer) Chunk(raw []byte) {
	var ev streamEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		s.start()
	case "content_block_start":
		s.start()
		if b := ev.ContentBlock; b.Type == "tool_use" {
			index := len(s.tools)
			s.tools[ev.Index] = index
			s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": index, "id": b.ID, "type": "function",
				"function": map[string]any{"name": b.Name, "arguments": ""}}}})
		}
	case "content_block_delta":
		s.start()
		switch d := ev.Delta; d.Type {
		case "text_delta":
			if d.Text != "" {
				s.delta(map[string]any{"content": d.Text})
			}
		case "thinking_delta":
			if d.Thinking != "" {
				s.delta(map[string]any{"reasoning_content": d.Thinking})
			}
		case "input_json_delta":
			if index, ok := s.tools[ev.Index]; ok && d.PartialJSON != "" {
				s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": index,
					"function": map[string]any{"arguments": d.PartialJSON}}}})
			}
		}
	case "message_delta":
		if ev.Delta.StopReason != "" {
			s.stop = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			s.usage = *ev.Usage
		}
	}
}

// Finish 结束流：发带 finish_reason 的最后一块、用量（客户端要了的话）和 [DONE]。
func (s *Streamer) Finish() {
	if s.finished {
		return
	}
	s.start()
	s.finished = true
	s.write(s.chunk([]any{map[string]any{"index": 0, "delta": map[string]any{}, "logprobs": nil,
		"finish_reason": finishReason(s.stop)}}, nil))
	if s.includeUsage {
		s.write(s.chunk([]any{}, usageFrom(s.usage)))
	}
	s.raw("[DONE]")
}

// Error 在流里发一个错误块（流已经开始，状态码改不了了），之后不再输出。
func (s *Streamer) Error(status int, message string) {
	if s.finished {
		return
	}
	s.finished = true
	s.write(ErrorBody(status, message))
}

// start 发第一块：只有 role 和空 content。
func (s *Streamer) start() {
	if s.started {
		return
	}
	s.started = true
	s.delta(map[string]any{"role": "assistant", "content": ""})
}

// delta 发一块只有一个 choice、还没结束的增量。
func (s *Streamer) delta(d map[string]any) {
	s.write(s.chunk([]any{map[string]any{"index": 0, "delta": d, "logprobs": nil, "finish_reason": nil}}, nil))
}

// chunk 构造 chat.completion.chunk。客户端要了用量时，按 OpenAI 的写法每块都带 usage（只有最后一块非 null）。
func (s *Streamer) chunk(choices []any, usage any) map[string]any {
	c := map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model, "choices": choices}
	if s.includeUsage {
		c["usage"] = usage
	}
	return c
}

func (s *Streamer) write(data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	s.raw(string(raw))
}

func (s *Streamer) raw(data string) {
	if s.err != nil {
		return
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", data); err != nil {
		s.err = err
	}
}
