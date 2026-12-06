package gemini

import (
	"bytes"
	"encoding/json"
	"net/http"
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

// usageMetadata 是 Gemini 的用量：promptTokenCount 含缓存读写，cachedContentTokenCount 是缓存读（没有时不给，
// 同 Gemini）；candidatesTokenCount 含思考（上游不单报思考的 token，不给 thoughtsTokenCount）。
func usageMetadata(u messagesUsage) map[string]any {
	prompt := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	m := map[string]any{"promptTokenCount": prompt, "candidatesTokenCount": u.OutputTokens, "totalTokenCount": prompt + u.OutputTokens}
	if u.CacheReadInputTokens > 0 {
		m["cachedContentTokenCount"] = u.CacheReadInputTokens
	}
	return m
}

// finishReason 把 Messages 的 stop_reason 换成 Gemini 的 finishReason。
func finishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "MAX_TOKENS"
	case "refusal":
		return "SAFETY"
	}
	return "STOP"
}

// partBuilder 按 Messages 内容块的顺序生成 parts：思考签名挂到思考之后的第一个 part 上（见包说明）。
type partBuilder struct{ sig string }

// signature 记下一个思考块的签名；之前的签名还没挂出去（两个思考块连着）时返回只带它的空文字 part。
func (b *partBuilder) signature(sig string) map[string]any {
	prev := b.flush()
	b.sig = sig
	return prev
}

// attach 把记下的签名挂到 p 上。
func (b *partBuilder) attach(p map[string]any) map[string]any {
	if b.sig != "" {
		p["thoughtSignature"] = b.sig
		b.sig = ""
	}
	return p
}

// flush 返回只带记下的签名的空文字 part，没有时返回 nil。
func (b *partBuilder) flush() map[string]any {
	if b.sig == "" {
		return nil
	}
	return b.attach(map[string]any{"text": ""})
}

func thoughtPart(text string) map[string]any { return map[string]any{"text": text, "thought": true} }

func textPart(text string) map[string]any { return map[string]any{"text": text} }

// callPart 是函数调用。id 是 Kiro 的工具调用 id，客户端在函数结果里带回时直接对上（不带也能按名字、顺序配，见 assignCallIDs）。
func callPart(id, name string, input json.RawMessage) map[string]any {
	var buf bytes.Buffer
	if len(input) == 0 || json.Compact(&buf, input) != nil || buf.String() == "null" {
		buf.Reset()
		buf.WriteString("{}")
	}
	return map[string]any{"functionCall": map[string]any{"id": id, "name": name, "args": json.RawMessage(buf.Bytes())}}
}

func appendPart(parts []any, p map[string]any) []any {
	if p == nil {
		return parts
	}
	return append(parts, p)
}

// candidate 构造 candidates 里的一项；finish 为空时不带 finishReason（流式的中间块）。
func candidate(parts []any, finish string) map[string]any {
	c := map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "index": 0}
	if finish != "" {
		c["finishReason"] = finish
	}
	return c
}

// ConvertResponse 把非流式 Messages 响应转成 GenerateContentResponse。
func ConvertResponse(raw []byte, req *Request) ([]byte, error) {
	var m messagesResponse
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	parts := []any{}
	var b partBuilder
	for _, blk := range m.Content {
		switch blk.Type {
		case "thinking":
			parts = appendPart(parts, b.flush())
			if blk.Thinking != "" {
				parts = append(parts, thoughtPart(blk.Thinking))
			}
			if blk.Signature != "" {
				b.sig = blk.Signature
			}
		case "redacted_thinking":
			parts = appendPart(parts, b.signature(redactedPrefix+blk.Data))
		case "text":
			if blk.Text != "" {
				parts = append(parts, b.attach(textPart(blk.Text)))
			}
		case "tool_use":
			parts = append(parts, b.attach(callPart(blk.ID, blk.Name, blk.Input)))
		}
	}
	parts = appendPart(parts, b.flush())
	return json.Marshal(map[string]any{
		"candidates":    []any{candidate(parts, finishReason(m.StopReason))},
		"usageMetadata": usageMetadata(m.Usage),
		"modelVersion":  req.Model,
		"responseId":    NewResponseID(),
	})
}

// NewResponseID 生成 responseId（同 Gemini 的形态，22 位字母数字）。
func NewResponseID() string { return randomString(22) }

// Status 按 HTTP 状态码给出 Gemini 错误的 status（google.rpc.Code 的名字）。
func Status(code int) string {
	switch code {
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case 499:
		return "CANCELLED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	}
	if code >= 500 {
		return "INTERNAL"
	}
	return "INVALID_ARGUMENT"
}

// ErrorBody 是 Gemini 的错误响应体（非流式的响应体、流式里的错误事件都是它）。
func ErrorBody(code int, message string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": message, "status": Status(code)}}
}

// ModelRecord 是 Gemini 格式的模型记录；上下文和输出上限不知道时（0）不给。
func ModelRecord(id, displayName string, inputLimit, outputLimit int) map[string]any {
	if displayName == "" {
		displayName = id
	}
	m := map[string]any{"name": "models/" + id, "displayName": displayName,
		"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent", "countTokens"}}
	if inputLimit > 0 {
		m["inputTokenLimit"] = inputLimit
	}
	if outputLimit > 0 {
		m["outputTokenLimit"] = outputLimit
	}
	return m
}

// ModelList 是 Gemini 格式的模型列表（一次全部返回，不分页）。
func ModelList(records []map[string]any) map[string]any { return map[string]any{"models": records} }
