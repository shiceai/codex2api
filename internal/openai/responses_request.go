package openai

// OpenAI Responses 接口（/v1/responses）的请求转换。只做无状态的部分：网关不存响应，previous_response_id、
// conversation、background 不支持，客户端每轮带上完整对话（Codex 就是这样，store: false）。
//
// 思考文字放在 reasoning 条目的 summary 里，签名放在 encrypted_content 里往返（客户端在 include 里要了
// reasoning.encrypted_content 时）；传回来时还原成带签名的思考块：Kiro 回放历史思考要文字和签名都在。
// Kiro 的 redacted 思考没有文字，内容加 redactedPrefix 前缀放进 encrypted_content。
//
// Kiro 只有函数工具：命名空间工具（namespace）里的函数展开成"命名空间__函数名"，自定义工具（custom，Codex 的
// apply_patch、exec 等自由文本工具）转成只有一个字符串参数 input 的函数；回给客户端时按 ResponsesRequest.Tools 还原。
// 工具除了顶层的 tools，还可以放在 input 里的 additional_tools 条目中（Codex 对它认识的 GPT 模型这样发），一并声明。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shiceai/codex2api/internal/kiro"
)

// redactedPrefix 标出 encrypted_content 里放的是 redacted 思考的内容，不是签名。
const redactedPrefix = "redacted:"

// defaultNamespace 是默认的命名空间：里面的工具就是顶层工具，调用时不带命名空间（Codex 把代码模式的 exec 等放在这里）。
const defaultNamespace = "functions"

// ResponsesRequest 是转换后的 Responses 请求。
type ResponsesRequest struct {
	// Model 是客户端请求的模型名（原样）。
	Model  string
	Stream bool
	// PromptCacheKey 是 prompt_cache_key，会话粘性用它认对话（Codex 填会话 ID）。
	PromptCacheKey string
	// EncryptedReasoning 是 include 里有 reasoning.encrypted_content：回给客户端的 reasoning 条目带上思考签名。
	EncryptedReasoning bool
	// Tools 记命名空间工具和自定义工具，键是发给上游的函数名；普通函数不记。
	Tools map[string]ToolRef
	// Echo 是响应对象里回显的请求参数（instructions、tools、reasoning 等）。
	Echo map[string]any
	// Messages 是转换后的 Messages 请求，Model 是客户端写的模型名，调用方解析别名后改写。
	Messages *kiro.MessagesRequest
	// Dropped 是去掉的不支持内容，记日志用。
	Dropped []string
}

// ToolRef 是客户端声明的工具形态。
type ToolRef struct {
	// Namespace 是所在的命名空间，回给客户端时和 Name 分开放。
	Namespace string
	// Name 是客户端的工具名（不带命名空间）。
	Name string
	// Custom 为真时是自定义工具：上游函数的参数是 {"input": 文本}，回给客户端时是 custom_tool_call。
	Custom bool
}

// responsesEchoDefaults 是响应对象里回显的请求参数和客户端没给时的默认值。
var responsesEchoDefaults = map[string]any{
	"instructions":        nil,
	"max_output_tokens":   nil,
	"metadata":            map[string]any{},
	"parallel_tool_calls": true,
	"reasoning":           map[string]any{"effort": nil, "summary": nil},
	"temperature":         nil,
	"text":                map[string]any{"format": map[string]any{"type": "text"}},
	"tool_choice":         "auto",
	"tools":               []any{},
	"top_p":               nil,
	"truncation":          "disabled",
}

// responsesBody 是 Responses 请求体里用到的字段。temperature、top_p 等采样参数上游不收，只回显。
type responsesBody struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       string          `json:"instructions"`
	Stream             bool            `json:"stream"`
	PreviousResponseID string          `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	Background         bool            `json:"background"`
	Include            []string        `json:"include"`
	PromptCacheKey     string          `json:"prompt_cache_key"`
	MaxOutputTokens    *int            `json:"max_output_tokens"`
	Tools              []responsesTool `json:"tools"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
	Reasoning          *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Text *struct {
		Format *struct {
			Type string `json:"type"`
		} `json:"format"`
	} `json:"text"`
}

// responsesItem 是 input 里的一个条目。各类型用到不同字段；内置工具的条目字段各异，只读 type。
type responsesItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// function_call、custom_tool_call 及其结果
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	// reasoning
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
	// additional_tools
	Tools json.RawMessage `json:"tools"`
}

// responsesPart 是消息内容（和工具结果、reasoning 的 summary）里的一项。
type responsesPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Refusal  string `json:"refusal"`
	ImageURL string `json:"image_url"`
	FileID   string `json:"file_id"`
	Filename string `json:"filename"`
}

// responsesTool 是工具声明：function、custom，或装着它们的 namespace；其它类型是内置工具。
type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Format      json.RawMessage `json:"format"`
	Tools       json.RawMessage `json:"tools"`
}

// ParseResponsesRequest 解析 Responses 请求体并转成 Messages 请求。
func ParseResponsesRequest(raw []byte) (*ResponsesRequest, error) {
	var in responsesBody
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, invalid("invalid request body: %s", err)
	}
	if strings.TrimSpace(in.Model) == "" {
		return nil, invalid("model: field required")
	}
	if in.PreviousResponseID != "" {
		return nil, invalid("previous_response_id: stored responses are not supported, send the whole conversation in input")
	}
	if !isNull(in.Conversation) {
		return nil, invalid("conversation: stored conversations are not supported, send the whole conversation in input")
	}
	if in.Background {
		return nil, invalid("background: background responses are not supported")
	}
	req := &ResponsesRequest{Model: in.Model, Stream: in.Stream, PromptCacheKey: strings.TrimSpace(in.PromptCacheKey), Tools: map[string]ToolRef{}}
	for _, v := range in.Include {
		if v == "reasoning.encrypted_content" {
			req.EncryptedReasoning = true
		}
	}
	// OpenAI 自动缓存前缀，这里用顶层的自动断点模拟（同 Chat Completions）。
	out := &kiro.MessagesRequest{Model: in.Model, Stream: in.Stream, CacheControl: &kiro.CacheControl{Type: "ephemeral"}}
	if in.Instructions != "" {
		out.System = append(out.System, kiro.Block{Type: "text", Text: in.Instructions})
	}
	c := responsesConverter{out: out, resp: req}
	if err := c.input(in.Input); err != nil {
		return nil, err
	}
	if err := c.tools(in.Tools, "tools"); err != nil {
		return nil, err
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = responsesToolChoice(in.ToolChoice)
	}
	if n := in.MaxOutputTokens; n != nil {
		if *n < 1 {
			return nil, invalid("max_output_tokens: must be at least 1")
		}
		out.MaxTokens = *n
	}
	if in.Reasoning != nil && !reasoning(out, in.Reasoning.Effort) {
		return nil, invalid("reasoning.effort: must be one of none, minimal, low, medium, high, xhigh, max")
	}
	if in.Text != nil && in.Text.Format != nil {
		switch typ := in.Text.Format.Type; typ {
		case "", "text":
		case "json_object", "json_schema":
			c.drop("text.format " + typ) // 上游没有结构化输出，和 Messages 入站一样忽略
		default:
			return nil, invalid("text.format.type: must be text, json_object or json_schema")
		}
	}
	req.Messages = out
	req.Echo = responsesEcho(raw)
	return req, nil
}

// responsesEcho 取响应对象里回显的请求参数，没给的用默认值。
func responsesEcho(raw []byte) map[string]any {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	echo := make(map[string]any, len(responsesEchoDefaults))
	for k, def := range responsesEchoDefaults {
		if v := fields[k]; !isNull(v) {
			echo[k] = v
		} else {
			echo[k] = def
		}
	}
	return echo
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

type responsesConverter struct {
	out  *kiro.MessagesRequest
	resp *ResponsesRequest
}

func (c *responsesConverter) drop(what string) { c.resp.Dropped = append(c.resp.Dropped, what) }

func (c *responsesConverter) append(role string, blocks ...kiro.Block) {
	appendBlocks(c.out, role, blocks)
}

// qualifiedName 是命名空间工具发给上游的函数名：命名空间__函数名（函数名已带这个前缀时不重复加；默认命名空间不加）。
func qualifiedName(namespace, name string) string {
	if namespace == "" || namespace == defaultNamespace || strings.HasPrefix(name, namespace+"__") {
		return name
	}
	return namespace + "__" + name
}

// input 转 input（字符串或条目数组）：开头连续的 system、developer 消息进系统提示，对话中间的转成用户消息里的
// <system-reminder>（同 Chat Completions）；user 消息和工具结果 → user，assistant 消息、工具调用、reasoning → assistant。
func (c *responsesConverter) input(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil || s == "" {
			return invalid("input: must not be empty")
		}
		c.append("user", kiro.Block{Type: "text", Text: s})
		return nil
	}
	var items []json.RawMessage
	if isNull(raw) || json.Unmarshal(raw, &items) != nil {
		return invalid("input: must be a string or an array of input items")
	}
	for i, rawItem := range items {
		var it responsesItem
		if err := json.Unmarshal(rawItem, &it); err != nil {
			return invalid("input.%d: must be an input item object", i)
		}
		typ := it.Type
		if typ == "" && it.Role != "" {
			typ = "message" // 简写的消息可以不带 type
		}
		var err error
		switch typ {
		case "message":
			err = c.message(it, i)
		case "function_call", "custom_tool_call":
			err = c.toolCall(it, typ == "custom_tool_call", i)
		case "function_call_output", "custom_tool_call_output":
			err = c.toolOutput(it, i)
		case "reasoning":
			c.reasoning(it)
		case "additional_tools":
			var tools []responsesTool
			if json.Unmarshal(it.Tools, &tools) != nil {
				err = invalid("input.%d.tools: must be an array of tools", i)
			} else {
				err = c.tools(tools, fmt.Sprintf("input.%d.tools", i))
			}
		case "item_reference":
			err = invalid("input.%d: item_reference needs stored items, which are not supported; send the items themselves", i)
		default:
			// 内置工具的调用和结果（web_search_call、local_shell_call 等）上游没有对应。
			c.drop(typ + " item")
		}
		if err != nil {
			return err
		}
	}
	if len(c.out.Messages) == 0 {
		return invalid("input: no content to send")
	}
	return nil
}

func (c *responsesConverter) message(it responsesItem, i int) error {
	parts, err := decodeResponsesParts(it.Content, fmt.Sprintf("input.%d.content", i))
	if err != nil {
		return err
	}
	switch it.Role {
	case "system", "developer":
		texts := c.texts(parts)
		if len(texts) == 0 {
			return nil
		}
		if len(c.out.Messages) == 0 {
			for _, t := range texts {
				c.out.System = append(c.out.System, kiro.Block{Type: "text", Text: t})
			}
			return nil
		}
		c.append("user", kiro.Block{Type: "text", Text: "<system-reminder>\n" + strings.Join(texts, "\n") + "\n</system-reminder>"})
	case "user":
		blocks, err := c.contentBlocks(parts, fmt.Sprintf("input.%d.content", i))
		if err != nil {
			return err
		}
		c.append("user", blocks...)
	case "assistant":
		for _, t := range c.texts(parts) {
			c.append("assistant", kiro.Block{Type: "text", Text: t})
		}
	default:
		return invalid("input.%d.role: must be system, developer, user or assistant", i)
	}
	return nil
}

// decodeResponsesParts 解析内容：字符串当成一个 input_text，null 或缺省为空。at 是字段路径，用在错误说明里。
func decodeResponsesParts(raw json.RawMessage, at string) ([]responsesPart, error) {
	raw = bytes.TrimSpace(raw)
	if isNull(raw) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, invalid("%s: %s", at, err)
		}
		return []responsesPart{{Type: "input_text", Text: s}}, nil
	}
	var parts []responsesPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, invalid("%s: must be a string or an array of content parts", at)
	}
	return parts, nil
}

// texts 取文字：input_text、output_text、text 和 refusal，其它内容去掉（system、assistant 消息只认文字）。
func (c *responsesConverter) texts(parts []responsesPart) []string {
	var out []string
	for _, p := range parts {
		text := p.Text
		switch p.Type {
		case "input_text", "output_text", "text":
		case "refusal":
			text = p.Refusal
		default:
			c.drop(p.Type + " content")
			continue
		}
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// contentBlocks 转用户消息和工具结果的内容：文字、图片照转；文件上游不支持，换成说明（见 kiro 包的转换），其它类型同样。
func (c *responsesConverter) contentBlocks(parts []responsesPart, at string) ([]kiro.Block, error) {
	var blocks []kiro.Block
	for j, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			if p.Text != "" {
				blocks = append(blocks, kiro.Block{Type: "text", Text: p.Text})
			}
		case "input_image":
			if p.FileID != "" {
				return nil, invalid("%s.%d.file_id: uploaded files (Files API) are not supported, send image_url instead", at, j)
			}
			src, err := imageURL(p.ImageURL)
			if err != nil {
				return nil, invalid("%s.%d.image_url: %s", at, j, err)
			}
			blocks = append(blocks, kiro.Block{Type: "image", Source: src})
		case "input_file":
			blocks = append(blocks, kiro.Block{Type: "document", Title: p.Filename})
		default:
			blocks = append(blocks, kiro.Block{Type: p.Type})
		}
	}
	return blocks, nil
}

// toolCall 转 function_call、custom_tool_call 为 tool_use；自定义工具的输入文本放进 {"input": 文本}。
func (c *responsesConverter) toolCall(it responsesItem, custom bool, i int) error {
	if it.Name == "" {
		return invalid("input.%d.name: field required", i)
	}
	var input json.RawMessage
	if custom {
		var text string
		_ = json.Unmarshal(it.Input, &text)
		input, _ = json.Marshal(map[string]string{"input": text})
	} else {
		var ok bool
		if input, ok = toolInput(it.Arguments); !ok {
			c.drop("tool call arguments that are not a JSON object")
		}
	}
	id := it.CallID
	if id == "" {
		id = "call_" + randomString(24)
	}
	c.append("assistant", kiro.Block{Type: "tool_use", ID: id, Name: qualifiedName(it.Namespace, it.Name), Input: input})
	return nil
}

// toolOutput 转工具结果为 tool_result：字符串原样，内容数组里的文字、图片照转。
func (c *responsesConverter) toolOutput(it responsesItem, i int) error {
	if it.CallID == "" {
		return invalid("input.%d.call_id: field required", i)
	}
	var content json.RawMessage
	switch out := bytes.TrimSpace(it.Output); {
	case isNull(out):
		content = json.RawMessage(`""`)
	case out[0] == '"':
		content = out
	default:
		parts, err := decodeResponsesParts(out, fmt.Sprintf("input.%d.output", i))
		if err != nil {
			return err
		}
		blocks, err := c.contentBlocks(parts, fmt.Sprintf("input.%d.output", i))
		if err != nil {
			return err
		}
		if content, err = json.Marshal(blocks); err != nil {
			return invalid("input.%d.output: %s", i, err)
		}
	}
	c.append("user", kiro.Block{Type: "tool_result", ToolUseID: it.CallID, ResultContent: content})
	return nil
}

// reasoning 转 reasoning 条目为思考块：带签名的 → 思考文字（summary，没有时取 content）加签名；redacted 的 →
// redacted_thinking；没有签名的去掉（Kiro 回放思考要签名）。
func (c *responsesConverter) reasoning(it responsesItem) {
	enc := it.EncryptedContent
	if enc == "" {
		c.drop("reasoning item without encrypted_content")
		return
	}
	if data, ok := strings.CutPrefix(enc, redactedPrefix); ok {
		c.append("assistant", kiro.Block{Type: "redacted_thinking", Data: data})
		return
	}
	text := reasoningText(it.Summary, "summary_text")
	if text == "" {
		text = reasoningText(it.Content, "reasoning_text")
	}
	c.append("assistant", kiro.Block{Type: "thinking", Thinking: text, Signature: enc})
}

// reasoningText 拼 reasoning 条目里 summary（summary_text）或 content（reasoning_text）的文字。
func reasoningText(raw json.RawMessage, typ string) string {
	var parts []responsesPart
	_ = json.Unmarshal(raw, &parts)
	var texts []string
	for _, p := range parts {
		if p.Type == typ && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// tools 转工具声明（顶层的 tools 或 additional_tools 条目里的，at 是字段路径）：function 照转，namespace 里的函数展开，
// custom 转成带 input 参数的函数；内置工具（web_search、file_search、local_shell 等）上游没有对应，去掉。
func (c *responsesConverter) tools(tools []responsesTool, at string) error {
	for i, t := range tools {
		at := fmt.Sprintf("%s.%d", at, i)
		switch t.Type {
		case "function", "custom":
			if err := c.declare(t, "", at); err != nil {
				return err
			}
		case "namespace":
			if t.Name == "" {
				return invalid("%s.name: field required", at)
			}
			var children []responsesTool
			if err := json.Unmarshal(t.Tools, &children); err != nil {
				return invalid("%s.tools: must be an array of tools", at)
			}
			for j, ch := range children {
				if ch.Type != "function" && ch.Type != "custom" {
					c.drop("tool type " + ch.Type)
					continue
				}
				if err := c.declare(ch, t.Name, fmt.Sprintf("%s.tools.%d", at, j)); err != nil {
					return err
				}
			}
		default:
			c.drop("tool type " + t.Type)
		}
	}
	return nil
}

// customSchema 是自定义工具转成函数后的参数：只有一个字符串 input。
var customSchema = json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"The raw input text for this tool."}},"required":["input"]}`)

// declare 声明一个 function 或 custom 工具，命名空间和自定义工具记进 Tools。
func (c *responsesConverter) declare(t responsesTool, namespace, at string) error {
	if t.Name == "" {
		return invalid("%s.name: field required", at)
	}
	name := qualifiedName(namespace, t.Name)
	desc := t.Description
	custom := t.Type == "custom"
	schema := t.Parameters
	if custom {
		// 自由文本工具：输入格式（如 Lark 语法）写进说明，模型按它写 input。
		var format struct {
			Type       string `json:"type"`
			Syntax     string `json:"syntax"`
			Definition string `json:"definition"`
		}
		if json.Unmarshal(t.Format, &format) == nil && format.Type == "grammar" && format.Definition != "" {
			desc = strings.TrimSpace(desc + "\n\nThe input must follow this " + format.Syntax + " grammar:\n" + format.Definition)
		}
		schema = customSchema
	} else if isNull(schema) {
		schema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if namespace == defaultNamespace {
		namespace = ""
	}
	if namespace != "" || custom {
		c.resp.Tools[name] = ToolRef{Namespace: namespace, Name: t.Name, Custom: custom}
	}
	c.out.Tools = append(c.out.Tools, kiro.Tool{Name: name, Description: desc, InputSchema: schema})
	return nil
}

// responsesToolChoice 把 tool_choice 换成 Messages 的写法（只给提示缓存的模拟用，见 toolChoice）：auto、none、required
// 同 Chat Completions；指定函数或自定义工具 → tool。其它写法（allowed_tools、内置工具）不带。
func responsesToolChoice(raw json.RawMessage) json.RawMessage {
	var obj struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return toolChoice(raw)
	}
	if (obj.Type != "function" && obj.Type != "custom") || obj.Name == "" {
		return nil
	}
	out, _ := json.Marshal(map[string]string{"type": "tool", "name": qualifiedName(obj.Namespace, obj.Name)})
	return out
}
