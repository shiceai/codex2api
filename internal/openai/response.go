package openai

import (
	"bytes"
	"encoding/json"
	"time"
)

// messagesResponse 是执行层返回的 Messages 响应（非流式）里用到的字段。
type messagesResponse struct {
	Content []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string        `json:"stop_reason"`
	Usage      messagesUsage `json:"usage"`
}

// messagesUsage 是 Messages 的用量（网关算出来的，见 kiro 包）。
type messagesUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

// Usage 是 OpenAI 的用量：prompt_tokens 含缓存读写，cached_tokens 是缓存读；completion_tokens 含思考
// （上游不单报思考的 token，不给 reasoning_tokens）。
type Usage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func usageFrom(u messagesUsage) Usage {
	var out Usage
	out.PromptTokens = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	out.CompletionTokens = u.OutputTokens
	out.TotalTokens = out.PromptTokens + out.CompletionTokens
	out.PromptTokensDetails.CachedTokens = u.CacheReadInputTokens
	return out
}

// finishReason 把 Messages 的 stop_reason 换成 OpenAI 的 finish_reason。
func finishReason(stop string) string {
	switch stop {
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

// compactArgs 把工具输入压成一行 JSON 字符串（OpenAI 的 arguments），缺省时是空对象。
func compactArgs(raw json.RawMessage) string {
	var buf bytes.Buffer
	if len(raw) == 0 || json.Compact(&buf, raw) != nil || buf.String() == "null" {
		return "{}"
	}
	return buf.String()
}

// ConvertResponse 把非流式 Messages 响应转成 chat.completion。model 原样回传客户端请求的模型名。
func ConvertResponse(raw []byte, model string) ([]byte, error) {
	var m messagesResponse
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	var text, reasoning []byte
	var calls []any
	for _, b := range m.Content {
		switch b.Type {
		case "text":
			text = append(text, b.Text...)
		case "thinking":
			reasoning = append(reasoning, b.Thinking...)
		case "tool_use":
			calls = append(calls, map[string]any{"id": b.ID, "type": "function",
				"function": map[string]any{"name": b.Name, "arguments": compactArgs(b.Input)}})
		}
	}
	message := map[string]any{"role": "assistant", "content": string(text)}
	if len(reasoning) > 0 {
		message["reasoning_content"] = string(reasoning)
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
		if len(text) == 0 {
			message["content"] = nil
		}
	}
	return json.Marshal(map[string]any{
		"id":      NewCompletionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "logprobs": nil,
			"finish_reason": finishReason(m.StopReason)}},
		"usage": usageFrom(m.Usage),
	})
}

// NewCompletionID 生成 chat.completion 的 id（chatcmpl- 加 29 位，同 OpenAI 的形态）。
func NewCompletionID() string { return "chatcmpl-" + randomString(29) }
