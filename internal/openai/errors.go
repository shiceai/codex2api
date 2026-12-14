// Package openai 是 OpenAI 格式的入站部分：错误响应、模型记录、Responses 流式中途出错时补发的事件。
package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// ErrorType 按状态码给出 OpenAI 的错误类型。
func ErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		if status >= 500 {
			return "server_error"
		}
		return "invalid_request_error"
	}
}

// ErrorBody 是 OpenAI 的错误响应体（非流式的响应体、流式里的错误块都是它）。
func ErrorBody(status int, message string) map[string]any {
	return map[string]any{"error": map[string]any{"message": message, "type": ErrorType(status), "param": nil, "code": nil}}
}

// ErrorBodyCode 同 ErrorBody，带上错误代码（code，为空时同 ErrorBody）。
func ErrorBodyCode(status int, message, code string) map[string]any {
	body := ErrorBody(status, message)
	if code != "" {
		body["error"].(map[string]any)["code"] = code
	}
	return body
}

// modelCreated 是模型记录的 created：上游没有发布时间，填固定值（2026-01-01）。
const modelCreated = 1767225600

// modelOwners 按模型名前缀给出 owned_by，没有对上的是 openai。
var modelOwners = []struct{ prefix, owner string }{
	{"claude", "anthropic"}, {"gpt", "openai"}, {"amazon", "amazon"}, {"deepseek", "deepseek"},
	{"glm", "zhipuai"}, {"grok", "xai"}, {"minimax", "minimax"}, {"qwen", "qwen"},
}

// ModelRecord 是 GET /v1/models（OpenAI 格式）里的一条。
func ModelRecord(id string) map[string]any {
	owner := "openai"
	lower := strings.ToLower(id)
	for _, o := range modelOwners {
		if strings.HasPrefix(lower, o.prefix) {
			owner = o.owner
			break
		}
	}
	return map[string]any{"id": id, "object": "model", "created": modelCreated, "owned_by": owner}
}

// ModelList 是 OpenAI 格式的模型列表。
func ModelList(records []map[string]any) map[string]any {
	return map[string]any{"object": "list", "data": records}
}

// ResponseID 从 Responses 事件流开头的一块里取响应 ID（response.created 的 response.id），取不到时为空。
func ResponseID(chunk []byte) string {
	for _, line := range bytes.Split(chunk, []byte("\n")) {
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:")); ok {
			if id := gjson.GetBytes(bytes.TrimSpace(data), "response.id").String(); id != "" {
				return id
			}
		}
	}
	return ""
}

// ResponseFailedEvent 是 Responses 流式中途出错时补发的 response.failed 事件，id 是响应 ID（不知道时为空），code 是
// 上游给的错误代码（为空时按状态码给，见 failedCode）。
func ResponseFailedEvent(id string, status int, code, message string) []byte {
	return fmt.Appendf(nil, "event: response.failed\ndata: %s\n\n", ResponseFailed(id, status, code, message))
}

// ResponseFailed 是 response.failed 事件的 JSON（ResponseFailedEvent 的 data，WebSocket 上一条消息就是它）。
func ResponseFailed(id string, status int, code, message string) []byte {
	if code == "" {
		code = failedCode(status)
	}
	resp := map[string]any{"id": id, "object": "response", "status": "failed",
		"error": map[string]any{"code": code, "message": message}}
	raw, _ := json.Marshal(map[string]any{"type": "response.failed", "response": resp})
	return raw
}

// failedCode 是 response.failed 里的错误码（Codex 按它决定是否重试：rate_limit_exceeded、server_error 会重试）。
func failedCode(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_exceeded"
	case status >= 400 && status < 500:
		return "invalid_prompt"
	}
	return "server_error"
}
