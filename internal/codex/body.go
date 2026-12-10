package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// droppedFields 是 Codex 后端不收的请求字段：采样参数、输出上限、缓存保留时长和 OpenAI 平台的账号字段，带上会被
// 400 拒绝。未实抓核对。
var droppedFields = []string{
	"max_output_tokens", "max_completion_tokens", "max_tokens", "temperature", "top_p", "frequency_penalty",
	"presence_penalty", "prompt_cache_retention", "chat_template_kwargs", "user", "metadata", "safety_identifier",
}

// prepareBody 把客户端的 Responses 请求体改成 Codex 后端收的样子（未实抓核对）：
//   - 模型换成 model，总是流式（Codex 后端只给 SSE，客户端要非流式时由执行层收成整个响应）；
//   - 没给 store 时补 false，没给 instructions 时补空串；
//   - 字符串 input 展开成一条 user 消息，system 角色的消息改成 developer；
//   - 回放的 reasoning 条目去掉 status，带加密内容时去掉明文 content；
//   - 去掉不收的字段（droppedFields）、stream_options.include_usage 和不起作用的空配置；
//   - 联网搜索工具 web_search_preview 改名 web_search；
//   - prompt_cache_key 和 client_metadata 里的会话类标识按账号映射，client_metadata 写上账号的安装身份（见 session.go）。
func prepareBody(raw []byte, model, installationID string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, fmt.Errorf("codex: request body is not a JSON object")
	}
	body["model"] = model
	body["stream"] = true
	if _, ok := body["store"]; !ok {
		body["store"] = false
	}
	if v, ok := body["instructions"]; !ok || v == nil {
		body["instructions"] = ""
	}
	if text, ok := body["input"].(string); ok {
		body["input"] = []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}}}}
	}
	if items, ok := body["input"].([]any); ok {
		for _, it := range items {
			item, ok := it.(map[string]any)
			if !ok {
				continue
			}
			switch item["type"] {
			case "message":
				if item["role"] == "system" {
					item["role"] = "developer"
				}
			case "reasoning":
				delete(item, "status")
				if enc, _ := item["encrypted_content"].(string); strings.TrimSpace(enc) != "" {
					if content, ok := item["content"].([]any); ok && len(content) > 0 {
						delete(item, "content")
					}
				}
			}
			normalizeSearchTool(item)
		}
	}
	for _, f := range droppedFields {
		delete(body, f)
	}
	if opts, ok := body["stream_options"].(map[string]any); ok {
		delete(opts, "include_usage")
		if len(opts) == 0 {
			delete(body, "stream_options")
		}
	}
	if body["truncation"] == "disabled" {
		delete(body, "truncation")
	}
	if list, ok := body["stop_sequences"].([]any); ok && len(list) == 0 {
		delete(body, "stop_sequences")
	}
	if opts, ok := body["prompt_cache_options"].(map[string]any); ok && len(opts) == 0 {
		delete(body, "prompt_cache_options")
	}
	if tools, ok := body["tools"].([]any); ok {
		for _, t := range tools {
			normalizeSearchTool(t)
		}
	}
	normalizeSearchTool(body["tool_choice"])
	meta, _ := body["client_metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	scopeClientMetadata(meta, installationID)
	body["client_metadata"] = meta
	if key, _ := body["prompt_cache_key"].(string); key != "" {
		body["prompt_cache_key"] = scopedCacheKey(installationID, key)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// normalizeSearchTool 把联网搜索工具的旧名字 web_search_preview 改成 Codex 认的 web_search，包括嵌在
// allowed_tools、namespace 等里的。
func normalizeSearchTool(v any) {
	tool, ok := v.(map[string]any)
	if !ok {
		return
	}
	switch tool["type"] {
	case "web_search_preview", "web_search_preview_2025_03_11":
		tool["type"] = "web_search"
	case "allowed_tools", "additional_tools", "tool_search_output", "namespace":
		if tools, ok := tool["tools"].([]any); ok {
			for _, t := range tools {
				normalizeSearchTool(t)
			}
		}
	}
}
