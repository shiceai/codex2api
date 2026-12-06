// Package openai 在 OpenAI Chat Completions 和 Anthropic Messages 之间转换：入站的 Chat Completions 请求转成 Messages
// 请求交给执行层，执行层返回的 Messages 响应（非流式 JSON、流式 SSE）转回 chat.completion 和 chat.completion.chunk。
// 只做格式转换，不碰网络。
//
// 思考内容放在 reasoning_content（DeepSeek 带起来的通行写法，OpenAI 本身没有这个字段，各家客户端大多认它）。
// OpenAI 格式没有放思考签名的位置，签名不回给客户端；历史里的 reasoning_content 没有签名，去掉。
package openai

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/shiceai/codex2api/internal/kiro"
)

// Request 是转换后的 Chat Completions 请求。
type Request struct {
	// Model 是客户端请求的模型名（原样）。
	Model  string
	Stream bool
	// IncludeUsage 是 stream_options.include_usage：流式最后多发一块用量。
	IncludeUsage bool
	// PromptCacheKey 是 prompt_cache_key（OpenAI 的缓存路由字段），会话粘性用它认对话。
	PromptCacheKey string
	// Messages 是转换后的 Messages 请求，Model 是客户端写的模型名，调用方解析别名后改写。
	Messages *kiro.MessagesRequest
	// Dropped 是去掉的不支持内容，记日志用。
	Dropped []string
}

// InvalidError 是请求本身不合法（400）。
type InvalidError struct{ msg string }

func (e *InvalidError) Error() string { return e.msg }

func invalid(format string, args ...any) error { return &InvalidError{fmt.Sprintf(format, args...)} }

// chatRequest 是 Chat Completions 请求体里用到的字段。temperature、top_p、stop、seed 等采样参数上游不收，不读。
type chatRequest struct {
	Model         string        `json:"model"`
	Messages      []chatMessage `json:"messages"`
	Stream        bool          `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	N                   *int            `json:"n"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Tools               []chatTool      `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	ReasoningEffort     string          `json:"reasoning_effort"`
	ResponseFormat      *struct {
		Type string `json:"type"`
	} `json:"response_format"`
	PromptCacheKey string `json:"prompt_cache_key"`
}

type chatMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
	ToolCallID string `json:"tool_call_id"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// contentPart 是消息内容数组里的一项。
type contentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Refusal  string          `json:"refusal"`
	ImageURL json.RawMessage `json:"image_url"`
	File     *struct {
		Filename string `json:"filename"`
	} `json:"file"`
}

// ParseRequest 解析 Chat Completions 请求体并转成 Messages 请求。
func ParseRequest(raw []byte) (*Request, error) {
	var in chatRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, invalid("invalid request body: %s", err)
	}
	if strings.TrimSpace(in.Model) == "" {
		return nil, invalid("model: field required")
	}
	if in.N != nil && *in.N != 1 {
		return nil, invalid("n: only 1 is supported")
	}
	if len(in.Messages) == 0 {
		return nil, invalid("messages: at least one message is required")
	}
	req := &Request{Model: in.Model, Stream: in.Stream, PromptCacheKey: strings.TrimSpace(in.PromptCacheKey)}
	if in.Stream && in.StreamOptions != nil {
		req.IncludeUsage = in.StreamOptions.IncludeUsage
	}
	// OpenAI 自动缓存前缀，这里用顶层的自动断点模拟（缓存读写按官方规则算，见 internal/promptcache）。
	out := &kiro.MessagesRequest{Model: in.Model, Stream: in.Stream, CacheControl: &kiro.CacheControl{Type: "ephemeral"}}
	c := converter{req: req, out: out}
	if err := c.messages(in.Messages); err != nil {
		return nil, err
	}
	if err := c.tools(in.Tools); err != nil {
		return nil, err
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = toolChoice(in.ToolChoice)
	}
	if in.MaxCompletionTokens != nil {
		out.MaxTokens = *in.MaxCompletionTokens
	} else if in.MaxTokens != nil {
		out.MaxTokens = *in.MaxTokens
	}
	if !reasoning(out, in.ReasoningEffort) {
		return nil, invalid("reasoning_effort: must be one of none, minimal, low, medium, high, xhigh, max")
	}
	if rf := in.ResponseFormat; rf != nil && rf.Type != "" && rf.Type != "text" {
		c.drop("response_format " + rf.Type) // 上游没有结构化输出，和 Messages 入站一样忽略
	}
	req.Messages = out
	return req, nil
}

type converter struct {
	req *Request
	out *kiro.MessagesRequest
}

func (c *converter) drop(what string) { c.req.Dropped = append(c.req.Dropped, what) }

// messages 转消息：开头连续的 system、developer 消息进系统提示，对话中间的转成用户消息里的 <system-reminder>
// （和 Messages 入站一个写法）；user、tool → user，assistant → assistant。
func (c *converter) messages(msgs []chatMessage) error {
	for i, m := range msgs {
		switch m.Role {
		case "system", "developer":
			parts, err := decodeParts(m.Content, i)
			if err != nil {
				return err
			}
			texts := partTexts(parts)
			if len(texts) == 0 {
				continue
			}
			if len(c.out.Messages) == 0 {
				for _, t := range texts {
					c.out.System = append(c.out.System, kiro.Block{Type: "text", Text: t})
				}
				continue
			}
			reminder := "<system-reminder>\n" + strings.Join(texts, "\n") + "\n</system-reminder>"
			c.append("user", kiro.Block{Type: "text", Text: reminder})
		case "user":
			blocks, err := c.userContent(m.Content, i)
			if err != nil {
				return err
			}
			c.append("user", blocks...)
		case "assistant":
			blocks, err := c.assistant(m, i)
			if err != nil {
				return err
			}
			c.append("assistant", blocks...)
		case "tool":
			if m.ToolCallID == "" {
				return invalid("messages.%d.tool_call_id: field required", i)
			}
			parts, err := decodeParts(m.Content, i)
			if err != nil {
				return err
			}
			result, _ := json.Marshal(strings.Join(partTexts(parts), "\n"))
			c.append("user", kiro.Block{Type: "tool_result", ToolUseID: m.ToolCallID, ResultContent: result})
		default:
			return invalid("messages.%d.role: must be system, developer, user, assistant or tool", i)
		}
	}
	if len(c.out.Messages) == 0 {
		return invalid("messages: no content to send")
	}
	return nil
}

func (c *converter) append(role string, blocks ...kiro.Block) { appendBlocks(c.out, role, blocks) }

// appendBlocks 追加一条消息；和上一条同一角色时合并进去（连续的 tool 消息、转成提醒的 system 消息等），
// 上游的历史要求一问一答。没有内容时不追加。
func appendBlocks(out *kiro.MessagesRequest, role string, blocks []kiro.Block) {
	if len(blocks) == 0 {
		return
	}
	if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
		out.Messages[n-1].Content = append(out.Messages[n-1].Content, blocks...)
		return
	}
	out.Messages = append(out.Messages, kiro.Message{Role: role, Content: blocks})
}

// decodeParts 解析消息内容：字符串当成一个 text 项，null 或缺省为空。
func decodeParts(raw json.RawMessage, i int) ([]contentPart, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, invalid("messages.%d.content: %s", i, err)
		}
		return []contentPart{{Type: "text", Text: s}}, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, invalid("messages.%d.content: must be a string or an array of content parts", i)
	}
	return parts, nil
}

// partTexts 取内容里的文字（text 项），其它项忽略。
func partTexts(parts []contentPart) []string {
	var out []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return out
}

// userContent 转用户消息的内容：文字、图片照转；音频、文件上游不支持，换成说明（见 kiro 包的转换），其它类型同样。
func (c *converter) userContent(raw json.RawMessage, i int) ([]kiro.Block, error) {
	parts, err := decodeParts(raw, i)
	if err != nil {
		return nil, err
	}
	var blocks []kiro.Block
	for j, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				blocks = append(blocks, kiro.Block{Type: "text", Text: p.Text})
			}
		case "image_url":
			src, err := imageSource(p.ImageURL)
			if err != nil {
				return nil, invalid("messages.%d.content.%d.image_url%s", i, j, err)
			}
			blocks = append(blocks, kiro.Block{Type: "image", Source: src})
		case "input_audio":
			blocks = append(blocks, kiro.Block{Type: "audio"})
		case "file":
			b := kiro.Block{Type: "document"}
			if p.File != nil {
				b.Title = p.File.Filename
			}
			blocks = append(blocks, b)
		default:
			blocks = append(blocks, kiro.Block{Type: p.Type})
		}
	}
	return blocks, nil
}

// imageSource 转 image_url（对象 {url, detail}，或直接是网址字符串），见 imageURL。错误说明以字段路径的剩余部分开头。
func imageSource(raw json.RawMessage) (*kiro.Source, error) {
	var url string
	if err := json.Unmarshal(raw, &url); err != nil {
		var obj struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return nil, errors.New(": must be an object with url")
		}
		url = obj.URL
	}
	src, err := imageURL(url)
	if err != nil {
		return nil, errors.New(".url: " + err.Error())
	}
	return src, nil
}

// imageURL 转图片网址：data URL → base64 来源；http(s) → url 来源（上游只收内联图片，kiro 包的转换换成一句说明）。
func imageURL(url string) (*kiro.Source, error) {
	switch {
	case url == "":
		return nil, errors.New("field required")
	case strings.HasPrefix(url, "data:"):
		meta, data, found := strings.Cut(strings.TrimPrefix(url, "data:"), ",")
		mediaType, isBase64 := strings.CutSuffix(meta, ";base64")
		if !found || !isBase64 || mediaType == "" || data == "" {
			return nil, errors.New("data URL must be base64 encoded with a media type")
		}
		return &kiro.Source{Type: "base64", MediaType: mediaType, Data: data}, nil
	case strings.HasPrefix(url, "http://"), strings.HasPrefix(url, "https://"):
		return &kiro.Source{Type: "url", URL: url}, nil
	}
	return nil, errors.New("must be an http(s) URL or a data URL")
}

// assistant 转助手消息：文字在前、工具调用在后。历史里的 reasoning_content 不带签名，去掉。
func (c *converter) assistant(m chatMessage, i int) ([]kiro.Block, error) {
	parts, err := decodeParts(m.Content, i)
	if err != nil {
		return nil, err
	}
	var blocks []kiro.Block
	for _, p := range parts {
		text := p.Text
		if p.Type == "refusal" {
			text = p.Refusal
		} else if p.Type != "text" {
			continue
		}
		if text != "" {
			blocks = append(blocks, kiro.Block{Type: "text", Text: text})
		}
	}
	if m.ReasoningContent != "" {
		c.drop("reasoning_content in history")
	}
	for j, tc := range m.ToolCalls {
		if tc.Function.Name == "" {
			return nil, invalid("messages.%d.tool_calls.%d.function.name: field required", i, j)
		}
		id := tc.ID
		if id == "" {
			id = "call_" + randomString(24)
		}
		input, ok := toolInput(tc.Function.Arguments)
		if !ok {
			c.drop("tool call arguments that are not a JSON object")
		}
		blocks = append(blocks, kiro.Block{Type: "tool_use", ID: id, Name: tc.Function.Name, Input: input})
	}
	return blocks, nil
}

// toolInput 把工具调用的 arguments（JSON 字符串，个别客户端直接给对象）转成工具输入；不是 JSON 对象时用空对象并返回
// false（调用方记下），不让一条坏历史拖垮整个请求。
func toolInput(raw json.RawMessage) (json.RawMessage, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		raw = json.RawMessage(s)
	}
	raw = bytes.TrimSpace(raw)
	var obj map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &obj) != nil || obj == nil {
		return json.RawMessage("{}"), len(raw) == 0
	}
	return raw, true
}

// tools 转 function 工具，其它类型（OpenAI 的内置工具等）上游没有对应，去掉。没有 parameters 时给一个空对象 schema。
func (c *converter) tools(tools []chatTool) error {
	for i, t := range tools {
		if t.Type != "function" || t.Function == nil {
			c.drop("tool type " + t.Type)
			continue
		}
		if t.Function.Name == "" {
			return invalid("tools.%d.function.name: field required", i)
		}
		schema := t.Function.Parameters
		if len(bytes.TrimSpace(schema)) == 0 || bytes.Equal(bytes.TrimSpace(schema), []byte("null")) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		c.out.Tools = append(c.out.Tools, kiro.Tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}
	return nil
}

// toolChoice 把 tool_choice 换成 Messages 的写法：auto → auto，none → none，required → any，指定函数 → tool。
// 上游不收这个字段，只给提示缓存的模拟用（改了会让缓存失效），认不出的不带。
func toolChoice(raw json.RawMessage) json.RawMessage {
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		switch mode {
		case "auto", "none":
			return json.RawMessage(`{"type":"` + mode + `"}`)
		case "required":
			return json.RawMessage(`{"type":"any"}`)
		}
		return nil
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &obj) != nil || obj.Type != "function" || obj.Function.Name == "" {
		return nil
	}
	out, _ := json.Marshal(map[string]string{"type": "tool", "name": obj.Function.Name})
	return out
}

// reasoning 转思考强度（Chat 的 reasoning_effort、Responses 的 reasoning.effort）：none 关掉思考（GPT 模型照传 none，
// 见 kiro 包的思考强度），minimal 按 low，其余档位照传；要了思考时返回思考文字（OpenAI 客户端写了档位就是想看推理过程）。
// 认不出的档位返回 false，调用方按自己的字段名回 400。
func reasoning(out *kiro.MessagesRequest, effort string) bool {
	switch e := strings.ToLower(strings.TrimSpace(effort)); e {
	case "":
	case "none":
		out.Thinking = &kiro.Thinking{Type: "disabled"}
		out.OutputConfig = &kiro.OutputConfig{Effort: e}
	case "minimal", "low", "medium", "high", "xhigh", "max":
		if e == "minimal" {
			e = "low"
		}
		out.Thinking = &kiro.Thinking{Type: "adaptive", Display: "summarized"}
		out.OutputConfig = &kiro.OutputConfig{Effort: e}
	default:
		return false
	}
	return true
}

const alphanumeric = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func randomString(n int) string {
	b := make([]byte, n)
	limit := big.NewInt(int64(len(alphanumeric)))
	for i := range b {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err) // crypto/rand 不会失败
		}
		b[i] = alphanumeric[v.Int64()]
	}
	return string(b)
}
