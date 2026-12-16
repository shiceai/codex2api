// Package anthropic2responses 是 Anthropic Messages 入站的转换：请求转成中间格式（OpenAI Responses），Responses 的
// 结果（非流式的响应对象、流式事件）转回 Messages；另有 count_tokens 的本地估算。
package anthropic2responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shiceai/codex2api/internal/convert"
)

// Converted 是转换好的请求，转回结果时要用到它记下的工具名和思考设置。
type Converted struct {
	// Body 是 Responses 请求体，Model 是客户端请求的模型名（Body 里也是它，执行层按解析别名后的模型发）。
	Body   []byte
	Model  string
	Stream bool
	// Effort 是推理强度（记进用量），Thinking 是客户端要不要思考内容（结果里带 thinking 块）。
	Effort   string
	Thinking bool
	// Skipped 是上游没有对应、转换时去掉的内容（如不支持的服务端工具），写进调试日志。
	Skipped []string
	// names 是缩短后的工具名 → 原名，结果里的工具调用按它还原。
	names map[string]string
}

// Options 是转换的选项。
type Options struct {
	// PromptCacheKey 是缓存路由键（一般是会话标识），同一对话的请求带同一个，上游能命中之前的缓存。为空时不带。
	PromptCacheKey string
	// Efforts 是目标模型支持的推理强度档位（从低到高，见 upstream.Model.Efforts），为空时不知道、要什么给什么。
	// 客户端要的强度模型不支持时往下取最近的一档，没有更低的再往上取。
	Efforts []string
}

type request struct {
	Model        string            `json:"model"`
	MaxTokens    *int64            `json:"max_tokens"`
	System       json.RawMessage   `json:"system"`
	Messages     []message         `json:"messages"`
	Stream       bool              `json:"stream"`
	Tools        []json.RawMessage `json:"tools"`
	ToolChoice   *toolChoice       `json:"tool_choice"`
	Thinking     *thinking         `json:"thinking"`
	OutputConfig *struct {
		Effort string          `json:"effort"`
		Format json.RawMessage `json:"format"`
	} `json:"output_config"`
	OutputFormat json.RawMessage `json:"output_format"`
	Temperature  *float64        `json:"temperature"`
	TopP         *float64        `json:"top_p"`
}

type thinking struct {
	Type         string `json:"type"`
	BudgetTokens int64  `json:"budget_tokens"`
}

type toolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
}

type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type block struct {
	Type   string  `json:"type"`
	Text   string  `json:"text"`
	Source *source `json:"source"`
	Title  string  `json:"title"`
	// tool_use
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
	// tool_result
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	// thinking
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type source struct {
	Type      string          `json:"type"`
	MediaType string          `json:"media_type"`
	Data      string          `json:"data"`
	URL       string          `json:"url"`
	FileID    string          `json:"file_id"`
	Content   json.RawMessage `json:"content"`
}

type toolDef struct {
	Type           string          `json:"type"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	InputSchema    json.RawMessage `json:"input_schema"`
	AllowedDomains []string        `json:"allowed_domains"`
	UserLocation   map[string]any  `json:"user_location"`
}

// attributionPrefix 是 Claude Code 放在系统提示第一块的归属行（每个请求带不同的指纹）：上游用不上，带上还会让每个
// 请求的开头都不同、缓存命中不了，转换时去掉。
const attributionPrefix = "x-anthropic-billing-header:"

// ConvertRequest 把 Messages 请求转成 Responses 请求：
//   - system 转成开头的 developer 消息（去掉 Claude Code 的归属行）；user 的文字、图片、文档转成 input_*，assistant
//     的正文转成 output_text；tool_use、tool_result 转成 function_call、function_call_output；
//   - 带签名的 thinking 块转回 reasoning（签名就是之前转出去的加密思考内容，上游能接着之前的思考）；
//   - 自定义工具转成 function 工具（参数定义整理成上游收的 JSON Schema，超过 64 个字符的工具名缩短，结果里还原），
//     联网搜索工具转成 web_search，其余服务端工具去掉；
//   - thinking、output_config.effort 转成推理强度，要加密思考内容（开了思考时转回 thinking 块的签名，下一轮补回推理也用，
//     见 convert.Replay），开了思考时另要思考摘要；
//   - 结构化输出转成 text.format，输出上限、采样参数照搬（上游不收的由上游适配去掉）。
func ConvertRequest(raw []byte, opts Options) (*Converted, error) {
	var in request
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("invalid request body: %v", err)
	}
	in.Model = strings.TrimSpace(in.Model)
	switch {
	case in.Model == "":
		return nil, errors.New("model: field required")
	case len(in.Messages) == 0:
		return nil, errors.New("messages: field required")
	}
	c := &Converted{Model: in.Model, Stream: in.Stream, names: map[string]string{}}
	c.Effort, c.Thinking = effortOf(&in)
	c.Effort = supportedEffort(c.Effort, opts.Efforts)

	items := make([]any, 0, len(in.Messages)+1)
	system, err := systemParts(in.System)
	if err != nil {
		return nil, fmt.Errorf("system: %v", err)
	}
	if len(system) > 0 {
		items = append(items, map[string]any{"type": "message", "role": "developer", "content": system})
	}
	msgs, err := c.convertMessages(in.Messages)
	if err != nil {
		return nil, err
	}
	items = append(items, msgs...)
	body := map[string]any{"model": in.Model, "input": items, "stream": in.Stream, "store": false}

	tools, err := c.convertTools(in.Tools)
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if tc := in.ToolChoice; tc != nil {
		switch tc.Type {
		case "auto":
			body["tool_choice"] = "auto"
		case "any":
			body["tool_choice"] = "required"
		case "none":
			body["tool_choice"] = "none"
		case "tool":
			body["tool_choice"] = map[string]any{"type": "function", "name": c.shortName(tc.Name)}
		}
		if tc.DisableParallelToolUse {
			body["parallel_tool_calls"] = false
		}
	}

	reasoning := map[string]any{}
	if c.Effort != "" {
		reasoning["effort"] = c.Effort
	}
	body["include"] = []string{"reasoning.encrypted_content"}
	if c.Thinking {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	if f := outputFormat(&in); f != nil {
		body["text"] = map[string]any{"format": f}
	}
	if in.MaxTokens != nil {
		body["max_output_tokens"] = *in.MaxTokens
	}
	if in.Temperature != nil {
		body["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		body["top_p"] = *in.TopP
	}
	if k := strings.TrimSpace(opts.PromptCacheKey); k != "" {
		body["prompt_cache_key"] = k
	}
	c.Body = convert.Marshal(body)
	return c, nil
}

// efforts 是 Anthropic 的推理强度档位，从低到高；和上游（Codex）的档位同名。
var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// effortOf 把思考设置转成推理强度，并返回客户端要不要思考内容：
//   - output_config.effort（low、medium、high、xhigh、max）同名直通；
//   - thinking.type 是 enabled 时按预算（只有旧模型用）：不超过 1024 是 low，不超过 8192 是 medium，不超过 24576
//     是 high，不超过 32768 是 xhigh，更多是 max；
//   - adaptive 没给 effort 时用上游的默认强度；disabled 用 low（上游没有不思考的档位，取最低的）；
//   - 都没给时用上游的默认强度，也不要思考内容。
func effortOf(in *request) (effort string, thinking bool) {
	if in.OutputConfig != nil {
		if e := strings.ToLower(strings.TrimSpace(in.OutputConfig.Effort)); slices.Contains(efforts, e) {
			effort = e
		}
	}
	if in.Thinking == nil {
		return effort, false
	}
	switch in.Thinking.Type {
	case "enabled":
		if effort == "" {
			switch b := in.Thinking.BudgetTokens; {
			case b <= 1024:
				effort = "low"
			case b <= 8192:
				effort = "medium"
			case b <= 24576:
				effort = "high"
			case b <= 32768:
				effort = "xhigh"
			default:
				effort = "max"
			}
		}
		return effort, true
	case "adaptive":
		return effort, true
	case "disabled":
		if effort == "" {
			effort = "low"
		}
	}
	return effort, false
}

// supportedEffort 把强度换成模型支持的档位（supported 从低到高）：支持或不知道（supported 为空、没有认得的档位）
// 时原样返回；不支持时往下取最近的一档，没有更低的再往上取。只在 efforts 的档位里取，不会换成 ultra 这类特殊档位。
func supportedEffort(effort string, supported []string) string {
	i := slices.Index(efforts, effort)
	if i < 0 || len(supported) == 0 || slices.Contains(supported, effort) {
		return effort
	}
	for j := i - 1; j >= 0; j-- {
		if slices.Contains(supported, efforts[j]) {
			return efforts[j]
		}
	}
	for j := i + 1; j < len(efforts); j++ {
		if slices.Contains(supported, efforts[j]) {
			return efforts[j]
		}
	}
	return effort
}

// systemParts 把 system（顶层的，或 messages 里 system 角色的内容：字符串或文字块数组）转成 input_text，去掉 Claude Code
// 的归属行。
func systemParts(raw json.RawMessage) ([]any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var texts []string
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, errors.New("invalid string")
		}
		texts = []string{s}
	} else {
		var blocks []block
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return nil, errors.New("must be a string or an array of text blocks")
		}
		for _, b := range blocks {
			texts = append(texts, b.Text)
		}
	}
	var out []any
	for _, t := range texts {
		if strings.TrimSpace(t) == "" || strings.HasPrefix(strings.TrimLeft(t, " \t\r\n"), attributionPrefix) {
			continue
		}
		out = append(out, map[string]any{"type": "input_text", "text": t})
	}
	return out, nil
}

// convertMessages 把消息历史转成 Responses 的 input。一条消息里的内容块按顺序转：文字、图片等攒成一条 message，
// 遇到工具调用、工具结果、思考时先把攒的发出去，再单独成一项。system 角色的消息（Claude Code 把环境信息这样放在
// 对话中间）照顶层 system 转成原位置的 developer 消息。
func (c *Converted) convertMessages(msgs []message) ([]any, error) {
	var items []any
	for i, m := range msgs {
		if m.Role == "system" {
			parts, err := systemParts(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content: %v", i, err)
			}
			if len(parts) > 0 {
				items = append(items, map[string]any{"type": "message", "role": "developer", "content": parts})
			}
			continue
		}
		if m.Role != "user" && m.Role != "assistant" {
			return nil, fmt.Errorf("messages[%d].role: unknown role %q", i, m.Role)
		}
		user := m.Role == "user"
		textType := "output_text"
		if user {
			textType = "input_text"
		}
		var parts []any
		flush := func() {
			if len(parts) > 0 {
				items = append(items, map[string]any{"type": "message", "role": m.Role, "content": parts})
				parts = nil
			}
		}
		blocks, err := contentBlocks(m.Content)
		if err != nil {
			return nil, fmt.Errorf("messages[%d].content: %v", i, err)
		}
		for j, b := range blocks {
			switch b.Type {
			case "text":
				if b.Text != "" {
					parts = append(parts, map[string]any{"type": textType, "text": b.Text})
				}
			case "image", "document":
				if !user {
					c.skip("assistant " + b.Type)
					continue
				}
				p, err := mediaPart(b)
				if err != nil {
					return nil, fmt.Errorf("messages[%d].content[%d]: %v", i, j, err)
				}
				parts = append(parts, p...)
			case "tool_use":
				flush()
				args := string(bytes.TrimSpace(b.Input))
				if args == "" || args == "null" {
					args = "{}"
				}
				items = append(items, map[string]any{"type": "function_call", "call_id": convert.ShortID(b.ID),
					"name": c.shortName(b.Name), "arguments": args})
			case "tool_result":
				flush()
				out, err := toolResult(b.Content)
				if err != nil {
					return nil, fmt.Errorf("messages[%d].content[%d]: %v", i, j, err)
				}
				items = append(items, map[string]any{"type": "function_call_output",
					"call_id": convert.ShortID(b.ToolUseID), "output": out})
			case "thinking":
				// 只认这里转出去的签名（上游的加密思考内容）；别处来的思考块上游解不开，去掉。
				if user || !codexSignature(b.Signature) {
					continue
				}
				flush()
				summary := []any{}
				if b.Thinking != "" {
					summary = append(summary, map[string]any{"type": "summary_text", "text": b.Thinking})
				}
				items = append(items, map[string]any{"type": "reasoning", "summary": summary,
					"encrypted_content": b.Signature})
			case "redacted_thinking":
			default:
				c.skip(b.Type)
			}
		}
		flush()
	}
	if len(items) == 0 {
		return nil, errors.New("messages: all messages are empty")
	}
	return items, nil
}

// codexSignature 判断思考块的签名是不是上游的加密思考内容（Fernet 令牌，以 gAAAAA 开头）。
func codexSignature(sig string) bool {
	return strings.HasPrefix(sig, "gAAAAA")
}

// contentBlocks 把消息内容（字符串或内容块数组）统一成内容块。
func contentBlocks(raw json.RawMessage) ([]block, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, errors.New("invalid string")
		}
		return []block{{Type: "text", Text: s}}, nil
	}
	var blocks []block
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, errors.New("must be a string or an array of content blocks")
	}
	return blocks, nil
}

// mediaPart 转图片、文档块：base64 的转成 data URL，网址、文件 ID 照搬；纯文本文档转成 input_text。
func mediaPart(b block) ([]any, error) {
	s := b.Source
	if s == nil {
		return nil, fmt.Errorf("%s.source: field required", b.Type)
	}
	if b.Type == "image" {
		img := map[string]any{"type": "input_image"}
		switch s.Type {
		case "base64":
			img["image_url"] = "data:" + s.MediaType + ";base64," + s.Data
		case "url":
			img["image_url"] = s.URL
		case "file":
			img["file_id"] = s.FileID
		default:
			return nil, fmt.Errorf("unsupported image source type %q", s.Type)
		}
		return []any{img}, nil
	}
	switch s.Type {
	case "text":
		return []any{map[string]any{"type": "input_text", "text": docText(b.Title, s.Data)}}, nil
	case "content":
		blocks, err := contentBlocks(s.Content)
		if err != nil {
			return nil, err
		}
		var out []any
		for _, cb := range blocks {
			switch cb.Type {
			case "text":
				out = append(out, map[string]any{"type": "input_text", "text": docText(b.Title, cb.Text)})
			case "image":
				p, err := mediaPart(cb)
				if err != nil {
					return nil, err
				}
				out = append(out, p...)
			}
		}
		return out, nil
	}
	f := map[string]any{"type": "input_file"}
	switch s.Type {
	case "base64":
		f["file_data"] = "data:" + s.MediaType + ";base64," + s.Data
		f["filename"] = docName(b.Title, s.MediaType)
	case "url":
		f["file_url"] = s.URL
	case "file":
		f["file_id"] = s.FileID
	default:
		return nil, fmt.Errorf("unsupported document source type %q", s.Type)
	}
	return []any{f}, nil
}

func docText(title, text string) string {
	if title == "" {
		return text
	}
	return title + "\n\n" + text
}

func docName(title, mediaType string) string {
	if title != "" {
		return title
	}
	if mediaType == "application/pdf" {
		return "document.pdf"
	}
	return "document"
}

// toolResult 转工具结果：字符串原样；全是文字时拼成一个字符串，带图片、文档时转成 input_* 数组。
func toolResult(raw json.RawMessage) (any, error) {
	blocks, err := contentBlocks(raw)
	if err != nil {
		return nil, err
	}
	var texts []string
	rich := make([]any, 0, len(blocks))
	onlyText := true
	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
			rich = append(rich, map[string]any{"type": "input_text", "text": b.Text})
		case "image", "document":
			p, err := mediaPart(b)
			if err != nil {
				return nil, err
			}
			onlyText = false
			rich = append(rich, p...)
		}
	}
	if onlyText {
		return strings.Join(texts, "\n"), nil
	}
	return rich, nil
}

// convertTools 转工具定义：自定义工具转成 function，联网搜索转成 web_search，其余服务端工具上游没有，去掉。
func (c *Converted) convertTools(raws []json.RawMessage) ([]any, error) {
	out := make([]any, 0, len(raws))
	for i, raw := range raws {
		var t toolDef
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("tools[%d]: invalid tool", i)
		}
		switch {
		case t.Type == "" || t.Type == "custom":
			if strings.TrimSpace(t.Name) == "" {
				return nil, fmt.Errorf("tools[%d].name: field required", i)
			}
			f := map[string]any{"type": "function", "name": c.shortName(t.Name),
				"parameters": convert.NormalizeSchema(t.InputSchema), "strict": false}
			if t.Description != "" {
				f["description"] = t.Description
			}
			out = append(out, f)
		case strings.HasPrefix(t.Type, "web_search_"):
			ws := map[string]any{"type": "web_search"}
			if len(t.AllowedDomains) > 0 {
				ws["filters"] = map[string]any{"allowed_domains": t.AllowedDomains}
			}
			if len(t.UserLocation) > 0 {
				loc := map[string]any{"type": "approximate"}
				for k, v := range t.UserLocation {
					if k != "type" {
						loc[k] = v
					}
				}
				ws["user_location"] = loc
			}
			out = append(out, ws)
		default:
			c.skip("tool " + t.Type)
		}
	}
	return out, nil
}

// outputFormat 转结构化输出（output_config.format，或早先的 output_format）：JSON Schema 转成 text.format。
// Messages 不要求 strict 模式那样每个属性都列进 required，这里按非 strict 发。
func outputFormat(in *request) any {
	raw := in.OutputFormat
	if in.OutputConfig != nil && len(in.OutputConfig.Format) > 0 {
		raw = in.OutputConfig.Format
	}
	var f struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil || f.Type != "json_schema" || len(f.Schema) == 0 {
		return nil
	}
	return map[string]any{"type": "json_schema", "name": "output", "schema": f.Schema, "strict": false}
}

// toolNameLimit 是上游工具名的长度上限。
const toolNameLimit = 64

// shortName 返回发给上游的工具名：不超过上限的原样，超过的缩成"前缀_哈希"（同一个名字总是缩成同一个），并记下原名。
func (c *Converted) shortName(name string) string {
	if len(name) <= toolNameLimit {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "_" + hex.EncodeToString(sum[:4])
	short := name[:toolNameLimit-len(suffix)] + suffix
	c.names[short] = name
	return short
}

// originalName 把上游返回的工具名还原成客户端的。
func (c *Converted) originalName(name string) string {
	if orig, ok := c.names[name]; ok {
		return orig
	}
	return name
}

func (c *Converted) skip(what string) {
	for _, s := range c.Skipped {
		if s == what {
			return
		}
	}
	c.Skipped = append(c.Skipped, what)
}
