// Package chat2responses 是 OpenAI Chat Completions 入站的转换：请求转成中间格式（OpenAI Responses），Responses 的
// 结果（非流式的响应对象、流式事件）转回 Chat Completions。
package chat2responses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shiceai/codex2api/internal/convert"
)

// Converted 是转换好的请求。
type Converted struct {
	// Body 是 Responses 请求体，Model 是客户端请求的模型名（Body 里也是它，执行层按解析别名后的模型发）。
	Body   []byte
	Model  string
	Stream bool
	// IncludeUsage 是流式时最后要不要补一块用量（stream_options.include_usage）。
	IncludeUsage bool
	// Effort 是推理强度（记进用量），PromptCacheKey 是客户端给的缓存路由键（会话粘性也用它认对话）。
	Effort         string
	PromptCacheKey string
}

// Options 是转换的选项。
type Options struct {
	// PromptCacheKey 是请求体里没有 prompt_cache_key 时带上的缓存路由键（一般是请求头里的会话标识），同一对话的请求
	// 带同一个，上游能命中之前的缓存。为空时不带。
	PromptCacheKey string
	// Efforts 是目标模型支持的推理强度档位（从低到高，见 upstream.Model.Efforts），为空时不知道、要什么给什么。
	// reasoning_effort 模型不支持时往下取最近的一档，没有更低的再往上取（如只从 low 起的模型收到 none 时用 low）。
	Efforts []string
}

// efforts 是 reasoning_effort 的档位，从低到高；和上游（Codex）的档位同名。
var efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// request 是 Chat Completions 请求里转换要用的字段，其余的不认（忽略）。
type request struct {
	Model               string            `json:"model"`
	Messages            []message         `json:"messages"`
	Stream              bool              `json:"stream"`
	StreamOptions       *streamOptions    `json:"stream_options"`
	N                   *int              `json:"n"`
	Tools               []json.RawMessage `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
	ResponseFormat      *responseFormat   `json:"response_format"`
	ReasoningEffort     string            `json:"reasoning_effort"`
	Verbosity           string            `json:"verbosity"`
	MaxCompletionTokens *int64            `json:"max_completion_tokens"`
	MaxTokens           *int64            `json:"max_tokens"`
	Temperature         *float64          `json:"temperature"`
	TopP                *float64          `json:"top_p"`
	PromptCacheKey      string            `json:"prompt_cache_key"`
	SafetyIdentifier    string            `json:"safety_identifier"`
	User                string            `json:"user"`
	ServiceTier         string            `json:"service_tier"`
	Metadata            json.RawMessage   `json:"metadata"`
	WebSearchOptions    json.RawMessage   `json:"web_search_options"`
	Functions           json.RawMessage   `json:"functions"`
	FunctionCall        json.RawMessage   `json:"function_call"`
	Modalities          []string          `json:"modalities"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type responseFormat struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"schema"`
		Strict      *bool           `json:"strict"`
	} `json:"json_schema"`
}

type message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []toolCall      `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
	Refusal    string          `json:"refusal"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function *struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
	Custom *struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"custom"`
}

type contentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Refusal  string          `json:"refusal"`
	ImageURL json.RawMessage `json:"image_url"`
	Detail   string          `json:"detail"` // input_image 的写法：detail 和 image_url（字符串）并列
	File     *struct {
		FileID   string `json:"file_id"`
		FileData string `json:"file_data"`
		Filename string `json:"filename"`
	} `json:"file"`
}

type tool struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	} `json:"function"`
	Custom *struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Format      *struct {
			Type    string `json:"type"`
			Grammar *struct {
				Definition string `json:"definition"`
				Syntax     string `json:"syntax"`
			} `json:"grammar"`
		} `json:"format"`
	} `json:"custom"`
}

// ConvertRequest 把 Chat Completions 请求转成 Responses 请求：
//   - system、developer 消息转成 developer 消息，user 的文字、图片、文件转成 input_*，assistant 的正文转成
//     output_text，工具调用和 tool 消息转成 function_call、function_call_output（custom 工具对应 custom_*）；
//   - tools、tool_choice、parallel_tool_calls 改成 Responses 的写法，web_search_options 转成联网搜索工具；
//   - response_format、verbosity 转成 text，reasoning_effort 按模型支持的档位转成 reasoning（并要思考摘要，转回 reasoning_content；
//     另要加密推理，下一轮补回推理用，见 convert.Replay）；
//   - 输出上限、采样参数等同义字段照搬（上游不收的由上游适配去掉）。
//
// 表达不了的（n 大于 1、音频、旧的 functions 写法）返回错误，由入站回 400。
func ConvertRequest(raw []byte, opts Options) (*Converted, error) {
	var in request
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("invalid request body: %v", err)
	}
	in.Model = strings.TrimSpace(in.Model)
	switch {
	case in.Model == "":
		return nil, errors.New("model: field required")
	case len(in.Messages) == 0:
		return nil, errors.New("messages: field required")
	case in.N != nil && *in.N > 1:
		return nil, errors.New("n: only 1 is supported")
	case notNull(in.Functions) || notNull(in.FunctionCall):
		return nil, errors.New("functions and function_call are not supported, use tools and tool_choice")
	}
	for _, m := range in.Modalities {
		if m != "text" {
			return nil, fmt.Errorf("modalities: %q output is not supported", m)
		}
	}

	items, err := convertMessages(in.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"model": in.Model, "input": items, "stream": in.Stream, "store": false}

	tools, err := convertTools(in.Tools)
	if err != nil {
		return nil, err
	}
	if notNull(in.WebSearchOptions) {
		tools = append(tools, webSearchTool(in.WebSearchOptions))
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if choice := convertToolChoice(in.ToolChoice); choice != nil {
		body["tool_choice"] = choice
	}
	if in.ParallelToolCalls != nil {
		body["parallel_tool_calls"] = *in.ParallelToolCalls
	}

	effort := convert.SupportedEffort(strings.TrimSpace(in.ReasoningEffort), efforts, opts.Efforts)
	reasoning := map[string]any{}
	if effort != "" {
		reasoning["effort"] = effort
	}
	if effort != "none" {
		reasoning["summary"] = "auto"
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	body["reasoning"] = reasoning

	text := map[string]any{}
	if f := convertFormat(in.ResponseFormat); f != nil {
		text["format"] = f
	}
	if in.Verbosity != "" {
		text["verbosity"] = in.Verbosity
	}
	if len(text) > 0 {
		body["text"] = text
	}

	switch {
	case in.MaxCompletionTokens != nil:
		body["max_output_tokens"] = *in.MaxCompletionTokens
	case in.MaxTokens != nil:
		body["max_output_tokens"] = *in.MaxTokens
	}
	if in.Temperature != nil {
		body["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		body["top_p"] = *in.TopP
	}
	for k, v := range map[string]string{"prompt_cache_key": in.PromptCacheKey, "safety_identifier": in.SafetyIdentifier,
		"user": in.User, "service_tier": in.ServiceTier} {
		if v = strings.TrimSpace(v); v != "" {
			body[k] = v
		}
	}
	if notNull(in.Metadata) {
		body["metadata"] = in.Metadata
	}
	if _, ok := body["prompt_cache_key"]; !ok && strings.TrimSpace(opts.PromptCacheKey) != "" {
		body["prompt_cache_key"] = strings.TrimSpace(opts.PromptCacheKey)
	}

	out := &Converted{Body: convert.Marshal(body), Model: in.Model, Stream: in.Stream, Effort: effort,
		PromptCacheKey: strings.TrimSpace(in.PromptCacheKey)}
	out.IncludeUsage = in.Stream && in.StreamOptions != nil && in.StreamOptions.IncludeUsage
	return out, nil
}

// convertMessages 把消息历史转成 Responses 的 input。tool 消息要和前面 assistant 的一个还没有结果的调用配对，按它认出
// 是 function 还是 custom 工具：带 tool_call_id 的按 ID 配对（可以隔着别的消息）；没带的配紧挨着的那批调用里第一个还没有
// 结果的。配不上的（没有这个调用、已经有结果、同一个 ID 有多个调用分不清）丢掉：上游不收没有对应调用的结果。
func convertMessages(msgs []message) ([]any, error) {
	items := make([]any, 0, len(msgs))
	// pending 是还没有结果的调用：call_id → 在 items 里的位置，-1 表示同一个 ID 有多个调用、结果归属不明。
	pending := map[string]int{}
	var batch []string // 紧挨着的那批调用（上一条不是 tool 的消息是 assistant 时它的调用），按顺序
	for i, m := range msgs {
		if m.Role != "tool" {
			batch = batch[:0]
		}
		switch m.Role {
		case "system", "developer", "user":
			parts, err := inputParts(m.Content, m.Role == "user")
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content: %v", i, err)
			}
			if len(parts) == 0 {
				continue
			}
			role := m.Role
			if role == "system" {
				role = "developer"
			}
			items = append(items, map[string]any{"type": "message", "role": role, "content": parts})
		case "assistant":
			parts, err := assistantParts(m)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content: %v", i, err)
			}
			if len(parts) > 0 {
				items = append(items, map[string]any{"type": "message", "role": "assistant", "content": parts})
			}
			for j, c := range m.ToolCalls {
				id := convert.ShortID(c.ID)
				var item map[string]any
				switch {
				case c.Custom != nil || c.Type == "custom":
					if c.Custom == nil {
						return nil, fmt.Errorf("messages[%d].tool_calls[%d].custom: field required", i, j)
					}
					item = map[string]any{"type": "custom_tool_call", "call_id": id, "name": c.Custom.Name, "input": c.Custom.Input}
				case c.Function != nil:
					item = map[string]any{"type": "function_call", "call_id": id, "name": c.Function.Name,
						"arguments": arguments(c.Function.Arguments)}
				default:
					return nil, fmt.Errorf("messages[%d].tool_calls[%d].function: field required", i, j)
				}
				if _, dup := pending[id]; dup {
					pending[id] = -1
				} else {
					pending[id] = len(items)
				}
				batch = append(batch, id)
				items = append(items, item)
			}
		case "tool":
			id := convert.ShortID(m.ToolCallID)
			if m.ToolCallID == "" {
				for _, b := range batch {
					if at, ok := pending[b]; ok && at >= 0 {
						id = b
						break
					}
				}
			}
			at, ok := pending[id]
			if id == "" || !ok || at < 0 {
				continue
			}
			delete(pending, id)
			output, err := toolOutput(m.Content)
			if err != nil {
				return nil, fmt.Errorf("messages[%d].content: %v", i, err)
			}
			typ := "function_call_output"
			if call, _ := items[at].(map[string]any); call["type"] == "custom_tool_call" {
				typ = "custom_tool_call_output"
			}
			items = append(items, map[string]any{"type": typ, "call_id": id, "output": output})
		case "function":
			return nil, fmt.Errorf("messages[%d].role: function messages are not supported, use tool messages", i)
		default:
			return nil, fmt.Errorf("messages[%d].role: unknown role %q", i, m.Role)
		}
	}
	if len(items) == 0 {
		return nil, errors.New("messages: all messages are empty")
	}
	return items, nil
}

// inputParts 把 system、developer、user 消息的内容转成 input_*。图片和文件只在 user 消息里认。
func inputParts(raw json.RawMessage, user bool) ([]any, error) {
	if s, ok, err := stringContent(raw); ok || err != nil {
		if s == "" {
			return nil, err
		}
		return []any{map[string]any{"type": "input_text", "text": s}}, err
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("must be a string or an array of content parts")
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text":
			if p.Text != "" {
				out = append(out, map[string]any{"type": "input_text", "text": p.Text})
			}
		case "image_url", "input_image":
			if !user {
				return nil, errors.New("images are only supported in user messages")
			}
			img, err := partImage(p)
			if err != nil {
				return nil, err
			}
			out = append(out, img)
		case "file":
			if !user || p.File == nil {
				return nil, errors.New("files are only supported in user messages")
			}
			f := map[string]any{"type": "input_file"}
			for k, v := range map[string]string{"file_id": p.File.FileID, "file_data": p.File.FileData, "filename": p.File.Filename} {
				if v != "" {
					f[k] = v
				}
			}
			if f["file_id"] == nil && f["file_data"] == nil {
				return nil, errors.New("file: file_id or file_data required")
			}
			out = append(out, f)
		case "input_audio":
			return nil, errors.New("audio input is not supported")
		default:
			return nil, fmt.Errorf("unsupported content part type %q", p.Type)
		}
	}
	return out, nil
}

// imagePart 转 image_url 内容块：{"url": …, "detail": …}，也认直接写成字符串的。
func imagePart(raw json.RawMessage) (map[string]any, error) {
	var url, detail string
	if s, ok, _ := stringContent(raw); ok {
		url = s
	} else {
		var v struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(raw, &v)
		url, detail = v.URL, v.Detail
	}
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("image_url.url: field required")
	}
	img := map[string]any{"type": "input_image", "image_url": url}
	if detail != "" {
		img["detail"] = detail
	}
	return img, nil
}

// assistantParts 把 assistant 消息的正文和拒绝转成 output_text、refusal。
func assistantParts(m message) ([]any, error) {
	var out []any
	if s, ok, err := stringContent(m.Content); ok || err != nil {
		if err != nil {
			return nil, err
		}
		if s != "" {
			out = append(out, map[string]any{"type": "output_text", "text": s})
		}
	} else {
		var parts []contentPart
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return nil, errors.New("must be a string or an array of content parts")
		}
		for _, p := range parts {
			switch p.Type {
			case "text", "output_text":
				if p.Text != "" {
					out = append(out, map[string]any{"type": "output_text", "text": p.Text})
				}
			case "refusal":
				if p.Refusal != "" {
					out = append(out, map[string]any{"type": "refusal", "refusal": p.Refusal})
				}
			default:
				return nil, fmt.Errorf("unsupported assistant content part type %q", p.Type)
			}
		}
	}
	if m.Refusal != "" {
		out = append(out, map[string]any{"type": "refusal", "refusal": m.Refusal})
	}
	return out, nil
}

// toolOutput 转 tool 消息的内容：字符串原样；内容块全是文字时拼成一个字符串，带图片时转成 input_* 数组。有的客户端把带图片的
// 内容块数组序列化成字符串放进来，认得出时（见 serializedImages）按内容块转，图片照样交给模型。
func toolOutput(raw json.RawMessage) (any, error) {
	if s, ok, err := stringContent(raw); ok || err != nil {
		parts := serializedImages(s)
		if err != nil || parts == nil {
			return s, err
		}
		raw = parts
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("must be a string or an array of content parts")
	}
	var text strings.Builder
	rich := make([]any, 0, len(parts))
	onlyText := true
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text":
			text.WriteString(p.Text)
			rich = append(rich, map[string]any{"type": "input_text", "text": p.Text})
		case "image_url", "input_image":
			img, err := partImage(p)
			if err != nil {
				return nil, err
			}
			onlyText = false
			rich = append(rich, img)
		default:
			return nil, fmt.Errorf("unsupported tool content part type %q", p.Type)
		}
	}
	if onlyText {
		return text.String(), nil
	}
	return rich, nil
}

// partImage 转图片内容块：image_url 的写法（{"url": …, "detail": …}）和 input_image 的写法（image_url 是字符串，
// detail 并列）。
func partImage(p contentPart) (map[string]any, error) {
	img, err := imagePart(p.ImageURL)
	if err == nil && p.Type == "input_image" && p.Detail != "" {
		img["detail"] = p.Detail
	}
	return img, err
}

// serializedImages 认被序列化成字符串的内容块数组：只有文字块和内联图片（data:image/…;base64,…）、至少一张图片、
// 没有多余字段、detail 是 auto、low、high、original 之一时返回数组本身，其余（普通文字、远程图片地址、别的块）返回 nil，
// 照字符串交给模型。
func serializedImages(s string) json.RawMessage {
	s = strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(s, "[") {
		return nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &parts) != nil {
		return nil
	}
	only := func(m map[string]json.RawMessage, keys ...string) bool {
		for k := range m {
			if !slices.Contains(keys, k) {
				return false
			}
		}
		return true
	}
	str := func(raw json.RawMessage) (string, bool) {
		var v string
		return v, len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &v) == nil
	}
	image := false
	for _, p := range parts {
		typ, _ := str(p["type"])
		var url string
		var detail json.RawMessage
		switch {
		case (typ == "text" || typ == "input_text") && len(p) == 2:
			if _, ok := str(p["text"]); !ok {
				return nil
			}
			continue
		case typ == "input_image" && only(p, "type", "image_url", "detail"):
			url, _ = str(p["image_url"])
			detail = p["detail"]
		case typ == "image_url" && len(p) == 2:
			var v map[string]json.RawMessage
			if json.Unmarshal(p["image_url"], &v) != nil || v == nil || !only(v, "url", "detail") {
				return nil
			}
			url, _ = str(v["url"])
			detail = v["detail"]
		default:
			return nil
		}
		mime, data, ok := strings.Cut(strings.TrimPrefix(url, "data:image/"), ";base64,")
		if !strings.HasPrefix(url, "data:image/") || !ok || mime == "" || strings.TrimSpace(data) == "" {
			return nil
		}
		if detail != nil {
			if d, ok := str(detail); !ok || !slices.Contains([]string{"auto", "low", "high", "original"}, d) {
				return nil
			}
		}
		image = true
	}
	if !image {
		return nil
	}
	return json.RawMessage(s)
}

// stringContent 认字符串和 null 的内容：ok 表示是这两种之一（null 算空串）。
func stringContent(raw json.RawMessage) (s string, ok bool, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", true, nil
	}
	if raw[0] != '"' {
		return "", false, nil
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", true, errors.New("invalid string")
	}
	return s, true, nil
}

// arguments 取工具调用的参数：按规范是 JSON 字符串，也认直接写成对象的；没有时是 {}。
func arguments(raw json.RawMessage) string {
	if s, ok, _ := stringContent(raw); ok {
		if strings.TrimSpace(s) == "" {
			return "{}"
		}
		return s
	}
	return string(bytes.TrimSpace(raw))
}

// convertTools 把 Chat 的工具定义转成 Responses 的：function 的定义从 function 里提到外层，custom 的 grammar 格式展开；
// 其余类型原样交给上游。
func convertTools(raws []json.RawMessage) ([]any, error) {
	out := make([]any, 0, len(raws))
	for i, raw := range raws {
		var t tool
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("tools[%d]: invalid tool", i)
		}
		switch t.Type {
		case "function":
			if t.Function == nil || strings.TrimSpace(t.Function.Name) == "" {
				return nil, fmt.Errorf("tools[%d].function.name: field required", i)
			}
			f := map[string]any{"type": "function", "name": t.Function.Name,
				"parameters": convert.NormalizeSchema(t.Function.Parameters), "strict": false}
			if t.Function.Description != "" {
				f["description"] = t.Function.Description
			}
			if t.Function.Strict != nil {
				f["strict"] = *t.Function.Strict
			}
			out = append(out, f)
		case "custom":
			if t.Custom == nil || strings.TrimSpace(t.Custom.Name) == "" {
				return nil, fmt.Errorf("tools[%d].custom.name: field required", i)
			}
			c := map[string]any{"type": "custom", "name": t.Custom.Name}
			if t.Custom.Description != "" {
				c["description"] = t.Custom.Description
			}
			if f := t.Custom.Format; f != nil {
				switch {
				case f.Type == "grammar" && f.Grammar != nil:
					c["format"] = map[string]any{"type": "grammar", "syntax": f.Grammar.Syntax, "definition": f.Grammar.Definition}
				case f.Type != "":
					c["format"] = map[string]any{"type": f.Type}
				}
			}
			out = append(out, c)
		default:
			out = append(out, raw)
		}
	}
	return out, nil
}

// webSearchTool 把 web_search_options 转成联网搜索工具（带上搜索范围和大致位置）。
func webSearchTool(raw json.RawMessage) map[string]any {
	var opts struct {
		SearchContextSize string `json:"search_context_size"`
		UserLocation      *struct {
			Approximate map[string]any `json:"approximate"`
		} `json:"user_location"`
	}
	_ = json.Unmarshal(raw, &opts)
	t := map[string]any{"type": "web_search"}
	if opts.SearchContextSize != "" {
		t["search_context_size"] = opts.SearchContextSize
	}
	if opts.UserLocation != nil && len(opts.UserLocation.Approximate) > 0 {
		loc := map[string]any{"type": "approximate"}
		for k, v := range opts.UserLocation.Approximate {
			loc[k] = v
		}
		t["user_location"] = loc
	}
	return t
}

// convertToolChoice 把 tool_choice 改成 Responses 的写法：字符串原样，指定工具的 {"type":"function","function":{"name"}}
// 改成 {"type":"function","name"}（custom 同理），allowed_tools 展开。
func convertToolChoice(raw json.RawMessage) any {
	if !notNull(raw) {
		return nil
	}
	if s, ok, _ := stringContent(raw); ok {
		return s
	}
	var c struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
		Custom *struct {
			Name string `json:"name"`
		} `json:"custom"`
		AllowedTools *struct {
			Mode  string            `json:"mode"`
			Tools []json.RawMessage `json:"tools"`
		} `json:"allowed_tools"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	switch {
	case c.Type == "function" && c.Function != nil:
		return map[string]any{"type": "function", "name": c.Function.Name}
	case c.Type == "custom" && c.Custom != nil:
		return map[string]any{"type": "custom", "name": c.Custom.Name}
	case c.Type == "allowed_tools" && c.AllowedTools != nil:
		tools := make([]any, 0, len(c.AllowedTools.Tools))
		for _, t := range c.AllowedTools.Tools {
			tools = append(tools, convertToolChoice(t))
		}
		return map[string]any{"type": "allowed_tools", "mode": c.AllowedTools.Mode, "tools": tools}
	}
	return raw
}

// convertFormat 把 response_format 转成 text.format：json_schema 的定义从 json_schema 里提到外层。
func convertFormat(f *responseFormat) any {
	if f == nil {
		return nil
	}
	switch f.Type {
	case "json_schema":
		if f.JSONSchema == nil {
			return nil
		}
		out := map[string]any{"type": "json_schema", "name": f.JSONSchema.Name, "schema": f.JSONSchema.Schema}
		if f.JSONSchema.Name == "" {
			out["name"] = "response"
		}
		if f.JSONSchema.Description != "" {
			out["description"] = f.JSONSchema.Description
		}
		if f.JSONSchema.Strict != nil {
			out["strict"] = *f.JSONSchema.Strict
		}
		return out
	case "json_object":
		return map[string]any{"type": "json_object"}
	}
	return nil
}

func notNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}
