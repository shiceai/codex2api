package gemini

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Streamer 把 Messages 流式响应的事件转成 streamGenerateContent 的 SSE：每个增量一块（文字、思考摘要各自成块，
// 函数调用攒齐参数后一整块，同 Gemini），最后一块带 finishReason 和用量。
type Streamer struct {
	w     io.Writer
	model string
	id    string

	parts partBuilder
	// sigs 是思考块（按 Messages 的块序号）收到的签名，块结束时交给 parts。
	sigs map[int]string
	// tools 是正在攒参数的函数调用（按块序号）。
	tools    map[int]*pendingTool
	stop     string
	usage    messagesUsage
	finished bool
	// err 是写客户端失败的错误，之后不再写。
	err error
}

type pendingTool struct {
	id, name string
	args     strings.Builder
}

// NewStreamer 创建转换器。w 每次写一整块 SSE，要自己负责 flush（见 server 包的 sseWriter）。
func NewStreamer(w io.Writer, req *Request) *Streamer {
	return &Streamer{w: w, model: req.Model, id: NewResponseID(), sigs: map[int]string{}, tools: map[int]*pendingTool{}}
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

// Chunk 处理一个 Messages 流式事件（SSE data 的内容）。用量取 message_delta 里的（最终的）。
func (s *Streamer) Chunk(raw []byte) {
	var ev streamEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "content_block_start":
		switch b := ev.ContentBlock; b.Type {
		case "thinking":
			s.emit(s.parts.flush())
		case "redacted_thinking":
			s.emit(s.parts.signature(redactedPrefix + b.Data))
		case "tool_use":
			s.tools[ev.Index] = &pendingTool{id: b.ID, name: b.Name}
		}
	case "content_block_delta":
		switch d := ev.Delta; d.Type {
		case "text_delta":
			if d.Text != "" {
				s.emit(s.parts.attach(textPart(d.Text)))
			}
		case "thinking_delta":
			if d.Thinking != "" {
				s.emit(thoughtPart(d.Thinking))
			}
		case "signature_delta":
			s.sigs[ev.Index] += d.Signature
		case "input_json_delta":
			if t := s.tools[ev.Index]; t != nil {
				t.args.WriteString(d.PartialJSON)
			}
		}
	case "content_block_stop":
		if sig := s.sigs[ev.Index]; sig != "" {
			delete(s.sigs, ev.Index)
			s.parts.sig = sig
		}
		if t := s.tools[ev.Index]; t != nil {
			delete(s.tools, ev.Index)
			s.emit(s.parts.attach(callPart(t.id, t.name, json.RawMessage(t.args.String()))))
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

// Finish 结束流：最后一块带 finishReason 和用量，还没挂出去的签名放在它的空文字 part 上。
func (s *Streamer) Finish() {
	if s.finished {
		return
	}
	s.finished = true
	last := s.parts.flush()
	if last == nil {
		last = textPart("")
	}
	s.write(map[string]any{"candidates": []any{candidate([]any{last}, finishReason(s.stop))},
		"usageMetadata": usageMetadata(s.usage), "modelVersion": s.model, "responseId": s.id})
}

// Error 在流里发一个错误事件（流已经开始，状态码改不了了），之后不再输出。
func (s *Streamer) Error(status int, message string) {
	if s.finished {
		return
	}
	s.finished = true
	s.write(ErrorBody(status, message))
}

// emit 发一块只有一个 part、还没结束的增量。
func (s *Streamer) emit(p map[string]any) {
	if p == nil || s.finished {
		return
	}
	s.write(map[string]any{"candidates": []any{candidate([]any{p}, "")}, "modelVersion": s.model, "responseId": s.id})
}

func (s *Streamer) write(data any) {
	if s.err != nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", raw); err != nil {
		s.err = err
	}
}
