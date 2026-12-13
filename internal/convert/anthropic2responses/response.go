package anthropic2responses

import (
	"encoding/json"
	"strings"

	"github.com/shiceai/codex2api/internal/convert"
)

// ConvertResponse 把 Responses 的响应对象转成 Messages 的 message：思考（客户端要了时）转成 thinking 块，签名是加密的
// 思考内容；正文转成 text 块；工具调用转成 tool_use 块（工具名还原）。
func (c *Converted) ConvertResponse(raw []byte) ([]byte, error) {
	resp, err := convert.ParseResponse(raw)
	if err != nil {
		return nil, err
	}
	content := []any{}
	toolUse := false
	for _, it := range resp.Output {
		switch it.Type {
		case "reasoning":
			if !c.Thinking {
				continue
			}
			text := summaryText(it.Summary)
			if text == "" && it.EncryptedContent == "" {
				continue
			}
			content = append(content, map[string]any{"type": "thinking", "thinking": text, "signature": it.EncryptedContent})
		case "message":
			var text strings.Builder
			for _, p := range it.Content {
				switch p.Type {
				case "output_text":
					text.WriteString(p.Text)
				case "refusal":
					text.WriteString(p.Refusal)
				}
			}
			if text.Len() > 0 {
				content = append(content, map[string]any{"type": "text", "text": text.String()})
			}
		case "function_call":
			toolUse = true
			content = append(content, map[string]any{"type": "tool_use", "id": it.CallID,
				"name": c.originalName(it.Name), "input": toolInput(it.Arguments)})
		}
	}
	out := map[string]any{
		"id": convert.NewID("msg_"), "type": "message", "role": "assistant", "model": c.Model, "content": content,
		"stop_reason": stopReason(resp, toolUse), "stop_sequence": nil, "usage": usage(resp.Usage, convert.WebSearches(resp.Output)),
	}
	return convert.Marshal(out), nil
}

// summaryText 把思考摘要的各段拼起来，段之间空一行。
func summaryText(parts []convert.Part) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// toolInput 把工具参数（JSON 字符串）转成 tool_use 的 input 对象，不是对象时用 {}。
func toolInput(args string) json.RawMessage {
	raw := json.RawMessage(strings.TrimSpace(args))
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

// stopReason：有工具调用是 tool_use；没完成的按原因是 max_tokens、refusal；其余是 end_turn。
func stopReason(resp *convert.Response, toolUse bool) string {
	switch {
	case toolUse:
		return "tool_use"
	case resp.IncompleteReason() == "max_output_tokens":
		return "max_tokens"
	case resp.IncompleteReason() == "content_filter":
		return "refusal"
	}
	return "end_turn"
}

// usage 把 Responses 的用量转成 Messages 的：Messages 的 input_tokens 不含读缓存和写缓存，两者另列。searches 是联网搜索
// 的次数，有搜索时写在 server_tool_use.web_search_requests。
func usage(u *convert.Usage, searches int64) map[string]any {
	m := map[string]any{"input_tokens": 0, "output_tokens": 0}
	if u != nil {
		cached, write := u.Cached(), u.CacheWrite()
		m = map[string]any{"input_tokens": max(u.InputTokens-cached-write, 0), "output_tokens": u.OutputTokens,
			"cache_read_input_tokens": cached, "cache_creation_input_tokens": write}
	}
	if searches > 0 {
		m["server_tool_use"] = map[string]any{"web_search_requests": searches}
	}
	return m
}
