package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// droppedFields 是 Codex 后端不收的请求字段：采样参数、输出上限、工具调用次数上限、缓存保留时长和 OpenAI 平台的账号字段，
// 带上会被 400 拒绝。未实抓核对；max_tool_calls 真号核对过（400 "Unsupported parameter"），官方 CLI 的请求体里也没有。
var droppedFields = []string{
	"max_output_tokens", "max_completion_tokens", "max_tokens", "temperature", "top_p", "frequency_penalty",
	"presence_penalty", "prompt_cache_retention", "chat_template_kwargs", "user", "metadata", "safety_identifier",
	"max_tool_calls",
}

// prepareBody 把客户端的 Responses 请求体改成 Codex 后端收的样子（未实抓核对）：
//   - 模型换成 model，总是流式（Codex 后端只给 SSE，客户端要非流式时由执行层收成整个响应）；
//   - 没给 store 时补 false（官方 CLI 的请求没有 instructions，不补）；
//   - 字符串 input 展开成一条 user 消息，system 角色的消息改成 developer；
//   - 回放的 reasoning 条目去掉 status，带加密内容时去掉明文 content；
//   - 去掉不收的字段（droppedFields）、stream_options.include_usage 和不起作用的空配置；
//   - 联网搜索工具 web_search_preview 改名 web_search；
//   - prompt_cache_key 和 client_metadata 里的会话类标识按账号映射，client_metadata 写上账号的安装身份（见 session.go）
//     和 originator（同 Originator 头，覆盖客户端写的；实抓 0.179.0 起带）；
//   - 正式请求（不是预热）没带 access_programs、账号目录里这个模型（native）声明了 cyber 的 standard 时补上
//     {"cyber":"standard"}，同官方 CLI（实抓：目录的 available_access_programs.cyber 是 ["standard"]，正式请求带这一项）；
//   - tz 不为空时，user 消息里环境信息的时区换成 tz（见 rewriteTimezone）；
//   - stripGit 时去掉 client_metadata 的 turn metadata 里的工作区 Git 信息（见 scopeTurnMetadata）。
//
// 返回改好的对象，由调用方按传输方式编码：走 WebSocket 时直接拿它拼帧（见 wsFrame），大请求体不用再编码、解析一遍。
func prepareBody(raw []byte, model, installationID string, native json.RawMessage, tz string, stripGit bool) (map[string]any, error) {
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
				if item["role"] == "user" && tz != "" {
					rewriteMessageTimezone(item, tz)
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
	scopeClientMetadata(meta, installationID, stripGit)
	meta["originator"] = clientOriginator
	body["client_metadata"] = meta
	if key, _ := body["prompt_cache_key"].(string); key != "" {
		body["prompt_cache_key"] = scopedCacheKey(installationID, key)
	}
	if _, ok := body["access_programs"]; !ok && body["generate"] != false && standardCyber(native) {
		body["access_programs"] = map[string]any{"cyber": "standard"}
	}
	return body, nil
}

// standardCyber 报告目录里的模型对象是否声明了 cyber 的 standard（available_access_programs.cyber 里有 "standard"）。
// 只认目录的明确声明，不按套餐或模型名推断。
func standardCyber(native json.RawMessage) bool {
	for _, v := range gjson.GetBytes(native, "available_access_programs.cyber").Array() {
		if v.String() == "standard" {
			return true
		}
	}
	return false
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

// 环境信息：Codex 客户端每轮在 user 消息里带的一段 input_text（实抓 0.177）：
//
//	<environment_context>
//	  <cwd>/cap/work</cwd>
//	  <shell>bash</shell>
//	  <current_date>2026-12-13</current_date>
//	  <timezone>Etc/UTC</timezone>
//	  …
//	</environment_context>
const (
	envContextOpen  = "<environment_context>"
	envContextClose = "</environment_context>"
	timezoneOpen    = "<timezone>"
	timezoneClose   = "</timezone>"
)

// rewriteMessageTimezone 把 user 消息里环境信息的时区换成 tz：content 是字符串，或 input_text 条目的数组。
func rewriteMessageTimezone(item map[string]any, tz string) {
	switch content := item["content"].(type) {
	case string:
		if s, ok := rewriteTimezone(content, tz); ok {
			item["content"] = s
		}
	case []any:
		for _, c := range content {
			part, ok := c.(map[string]any)
			if !ok || part["type"] != "input_text" {
				continue
			}
			if text, ok := part["text"].(string); ok {
				if s, ok := rewriteTimezone(text, tz); ok {
					part["text"] = s
				}
			}
		}
	}
}

// rewriteTimezone 把一段环境信息里的时区换成 tz：整段（去掉首尾空白）由 environment_context 包住、里面恰好一个
// timezone 元素且只有文本时才换，其余原样（客户端引用的示例、不认识的写法都不动）。日期不改：历史消息要保持原样，
// 上游的缓存才能命中。没有 timezone 时不补。
func rewriteTimezone(text, tz string) (string, bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, envContextOpen) || !strings.HasSuffix(t, envContextClose) ||
		strings.Count(text, envContextOpen) != 1 || strings.Count(text, timezoneOpen) != 1 {
		return text, false
	}
	start := strings.Index(text, timezoneOpen) + len(timezoneOpen)
	n := strings.Index(text[start:], timezoneClose)
	if n < 0 || strings.ContainsAny(text[start:start+n], "<>") {
		return text, false
	}
	if text[start:start+n] == tz {
		return text, false
	}
	return text[:start] + tz + text[start+n:], true
}
