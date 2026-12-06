// Package gemini 在 Gemini 原生接口（generateContent、streamGenerateContent、countTokens）和 Anthropic Messages 之间
// 转换：入站的 Gemini 请求转成 Messages 请求交给执行层，执行层返回的 Messages 响应（非流式 JSON、流式 SSE）转回
// GenerateContentResponse。只做格式转换，不碰网络。
//
// 字段名两种写法都认：官方按 proto JSON 解析，camelCase 和 snake_case 都收（SDK 发 camelCase，文档里的 curl 示例
// 常用 snake_case）。只改协议字段这一层，不碰函数参数、schema 里的属性名这类用户数据（见 decodeCamel）。
//
// 思考签名：Claude 的思考块要连同签名回放。回给客户端时签名放在思考之后的第一个 part（文字或函数调用）的
// thoughtSignature 上，后面没有 part 时补一个只带签名的空文字 part，和 Gemini 3 的写法一样，客户端照 Gemini 的
// 要求原样带回即可；带回的历史里，签名之前的 thought part 的文字和签名合成一个思考块。
package gemini

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/shiceai/codex2api/internal/kiro"
)

// redactedPrefix 标出 thoughtSignature 里放的是 Kiro 的 redacted_thinking 数据，带回时还原成 redacted_thinking 块。
const redactedPrefix = "redacted:"

// dummySignatures 是 Gemini 文档里给客户端占位用的签名（换模型、自己拼历史时填），不是真签名，去掉。
var dummySignatures = []string{"skip_thought_signature_validator", "context_engineering_is_the_way_to_go"}

// Request 是转换后的 Gemini 请求。
type Request struct {
	// Model 是客户端请求的模型名（路径里的，原样回给客户端）。
	Model  string
	Stream bool
	// Messages 是转换后的 Messages 请求，Model 是客户端写的模型名，调用方解析别名后改写。
	Messages *kiro.MessagesRequest
	// Dropped 是去掉的不支持内容，记日志用。
	Dropped []string
}

// InvalidError 是请求本身不合法（400）。
type InvalidError struct{ msg string }

func (e *InvalidError) Error() string { return e.msg }

func invalid(format string, args ...any) error { return &InvalidError{fmt.Sprintf(format, args...)} }

// generateRequest 是 generateContent 请求体里用到的字段。safetySettings 和采样参数（temperature、topP、stopSequences 等）
// 上游不收，不读。
type generateRequest struct {
	Contents          []content         `json:"contents"`
	SystemInstruction json.RawMessage   `json:"systemInstruction"`
	Tools             []tool            `json:"tools"`
	ToolConfig        *toolConfig       `json:"toolConfig"`
	GenerationConfig  *generationConfig `json:"generationConfig"`
	CachedContent     string            `json:"cachedContent"`
}

func (r *generateRequest) UnmarshalJSON(b []byte) error {
	type plain generateRequest
	return decodeCamel(b, (*plain)(r))
}

type content struct {
	Role  string `json:"role"`
	Parts []part `json:"parts"`
}

type part struct {
	Text                json.RawMessage   `json:"text"`
	Thought             bool              `json:"thought"`
	ThoughtSignature    string            `json:"thoughtSignature"`
	InlineData          *blob             `json:"inlineData"`
	FileData            *fileData         `json:"fileData"`
	FunctionCall        *functionCall     `json:"functionCall"`
	FunctionResponse    *functionResponse `json:"functionResponse"`
	ExecutableCode      json.RawMessage   `json:"executableCode"`
	CodeExecutionResult json.RawMessage   `json:"codeExecutionResult"`
}

func (p *part) UnmarshalJSON(b []byte) error {
	type plain part
	return decodeCamel(b, (*plain)(p))
}

// text 取 part 的文字。个别客户端把 text 写成数组（字符串或 {"text": ...}），按元素用换行连起来。
func (p *part) text() string {
	var s string
	if json.Unmarshal(p.Text, &s) == nil {
		return s
	}
	var items []json.RawMessage
	if json.Unmarshal(p.Text, &items) != nil {
		return ""
	}
	var pieces []string
	for _, item := range items {
		var obj struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(item, &s) == nil {
			pieces = append(pieces, s)
		} else if json.Unmarshal(item, &obj) == nil && obj.Text != "" {
			pieces = append(pieces, obj.Text)
		}
	}
	return strings.Join(pieces, "\n")
}

type blob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

func (b *blob) UnmarshalJSON(raw []byte) error {
	type plain blob
	return decodeCamel(raw, (*plain)(b))
}

type fileData struct {
	MimeType string `json:"mimeType"`
	FileURI  string `json:"fileUri"`
}

func (f *fileData) UnmarshalJSON(raw []byte) error {
	type plain fileData
	return decodeCamel(raw, (*plain)(f))
}

type functionCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type functionResponse struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
	// Parts 是函数结果里的媒体（Gemini 3 的多模态函数结果，inlineData 或 fileData）。
	Parts []part `json:"parts"`
}

// tool 是 tools 里的一项：functionDeclarations，或者内置工具（googleSearch、codeExecution、urlContext 等）。
type tool struct {
	FunctionDeclarations []functionDeclaration
	// builtin 是这一项里内置工具的名字（camelCase）。
	builtin []string
}

func (t *tool) UnmarshalJSON(b []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	for k, v := range fields {
		if name := snakeToCamel(k); name != "functionDeclarations" {
			t.builtin = append(t.builtin, name)
		} else if err := json.Unmarshal(v, &t.FunctionDeclarations); err != nil {
			return err
		}
	}
	slices.Sort(t.builtin)
	return nil
}

type functionDeclaration struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Parameters 是 Gemini 的 Schema（OpenAPI 子集，类型名大写），ParametersJSONSchema 是标准 JSON Schema，二选一。
	Parameters           json.RawMessage `json:"parameters"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
}

func (f *functionDeclaration) UnmarshalJSON(b []byte) error {
	type plain functionDeclaration
	return decodeCamel(b, (*plain)(f))
}

type toolConfig struct {
	FunctionCallingConfig *functionCallingConfig `json:"functionCallingConfig"`
}

func (t *toolConfig) UnmarshalJSON(b []byte) error {
	type plain toolConfig
	return decodeCamel(b, (*plain)(t))
}

type functionCallingConfig struct {
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames"`
}

func (f *functionCallingConfig) UnmarshalJSON(b []byte) error {
	type plain functionCallingConfig
	return decodeCamel(b, (*plain)(f))
}

type generationConfig struct {
	MaxOutputTokens    *int            `json:"maxOutputTokens"`
	CandidateCount     *int            `json:"candidateCount"`
	ResponseMimeType   string          `json:"responseMimeType"`
	ResponseSchema     json.RawMessage `json:"responseSchema"`
	ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
	ResponseModalities []string        `json:"responseModalities"`
	ThinkingConfig     *thinkingConfig `json:"thinkingConfig"`
}

func (g *generationConfig) UnmarshalJSON(b []byte) error {
	type plain generationConfig
	return decodeCamel(b, (*plain)(g))
}

type thinkingConfig struct {
	IncludeThoughts *bool  `json:"includeThoughts"`
	ThinkingBudget  *int   `json:"thinkingBudget"`
	ThinkingLevel   string `json:"thinkingLevel"`
}

func (t *thinkingConfig) UnmarshalJSON(b []byte) error {
	type plain thinkingConfig
	return decodeCamel(b, (*plain)(t))
}

// decodeCamel 解析一层 JSON 对象：snake_case 的键先换成 camelCase（两种写法都有时用 camelCase 的），值原样交给
// 字段的类型去解析，所以只改这一层的键。
func decodeCamel(raw []byte, v any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	var snake []string
	for k := range fields {
		if strings.Contains(k, "_") {
			snake = append(snake, k)
		}
	}
	if len(snake) == 0 {
		return json.Unmarshal(raw, v)
	}
	for _, k := range snake {
		val := fields[k]
		delete(fields, k)
		if camel := snakeToCamel(k); fields[camel] == nil {
			fields[camel] = val
		}
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func snakeToCamel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// ParseRequest 解析 generateContent 的请求体并转成 Messages 请求。model 是路径里的模型名（不带 models/）。
func ParseRequest(raw []byte, model string, stream bool) (*Request, error) {
	var in generateRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, invalid("invalid request body: %s", err)
	}
	return convert(&in, model, stream)
}

// ParseCountTokens 解析 countTokens 的请求体：contents，或完整的 generateContentRequest（带系统提示、工具时）。
func ParseCountTokens(raw []byte, model string) (*kiro.MessagesRequest, error) {
	var wrapper struct {
		Contents               json.RawMessage `json:"contents"`
		GenerateContentRequest json.RawMessage `json:"generateContentRequest"`
	}
	if err := decodeCamel(raw, &wrapper); err != nil {
		return nil, invalid("invalid request body: %s", err)
	}
	if len(bytes.TrimSpace(wrapper.GenerateContentRequest)) > 0 {
		raw = wrapper.GenerateContentRequest
	}
	req, err := ParseRequest(raw, model, false)
	if err != nil {
		return nil, err
	}
	return req.Messages, nil
}

func convert(in *generateRequest, model string, stream bool) (*Request, error) {
	if strings.TrimSpace(in.CachedContent) != "" {
		return nil, invalid("cachedContent: context caching is not supported, send the full contents instead")
	}
	if len(in.Contents) == 0 {
		return nil, invalid("contents: at least one content is required")
	}
	req := &Request{Model: model, Stream: stream}
	// Gemini 自动缓存前缀，这里用顶层的自动断点模拟（缓存读写按官方规则算，见 internal/promptcache）。
	out := &kiro.MessagesRequest{Model: model, Stream: stream, CacheControl: &kiro.CacheControl{Type: "ephemeral"}}
	c := converter{req: req, out: out}
	if err := c.system(in.SystemInstruction); err != nil {
		return nil, err
	}
	assignCallIDs(in.Contents)
	if err := c.contents(in.Contents); err != nil {
		return nil, err
	}
	if err := c.tools(in.Tools); err != nil {
		return nil, err
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = toolChoice(in.ToolConfig)
	}
	if g := in.GenerationConfig; g != nil {
		if g.CandidateCount != nil && *g.CandidateCount > 1 {
			return nil, invalid("generationConfig.candidateCount: only 1 is supported")
		}
		if g.MaxOutputTokens != nil {
			out.MaxTokens = *g.MaxOutputTokens
		}
		if strings.EqualFold(g.ResponseMimeType, "application/json") || len(g.ResponseSchema) > 0 || len(g.ResponseJSONSchema) > 0 {
			c.drop("structured output") // 上游没有结构化输出，和 Messages 入站一样忽略
		}
		for _, m := range g.ResponseModalities {
			if !strings.EqualFold(m, "TEXT") {
				c.drop("response modality " + m)
			}
		}
		if err := thinking(out, g.ThinkingConfig); err != nil {
			return nil, err
		}
	}
	req.Messages = out
	return req, nil
}

type converter struct {
	req *Request
	out *kiro.MessagesRequest
}

func (c *converter) drop(what string) { c.req.Dropped = append(c.req.Dropped, what) }

// append 追加一条消息；和上一条同一角色时合并进去，上游的历史要求一问一答。没有内容时不追加。
func (c *converter) append(role string, blocks []kiro.Block) {
	if len(blocks) == 0 {
		return
	}
	if n := len(c.out.Messages); n > 0 && c.out.Messages[n-1].Role == role {
		c.out.Messages[n-1].Content = append(c.out.Messages[n-1].Content, blocks...)
		return
	}
	c.out.Messages = append(c.out.Messages, kiro.Message{Role: role, Content: blocks})
}

// system 转 systemInstruction：带 parts 的 content（也收直接写成字符串的），取其中的文字。
func (c *converter) system(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s != "" {
			c.out.System = append(c.out.System, kiro.Block{Type: "text", Text: s})
		}
		return nil
	}
	var ct content
	if err := json.Unmarshal(raw, &ct); err != nil {
		return invalid("systemInstruction: must be a content with parts")
	}
	for _, p := range ct.Parts {
		if t := p.text(); t != "" {
			c.out.System = append(c.out.System, kiro.Block{Type: "text", Text: t})
		} else if len(p.Text) == 0 {
			c.drop("non-text part in systemInstruction")
		}
	}
	return nil
}

// contents 转对话：user（和旧写法的 function）→ user，model → assistant。
func (c *converter) contents(contents []content) error {
	for i, ct := range contents {
		switch ct.Role {
		case "user", "", "function":
			blocks, err := c.userParts(ct.Parts, i)
			if err != nil {
				return err
			}
			c.append("user", blocks)
		case "model":
			blocks, err := c.modelParts(ct.Parts, i)
			if err != nil {
				return err
			}
			c.append("assistant", blocks)
		default:
			return invalid("contents.%d.role: must be user or model", i)
		}
	}
	if len(c.out.Messages) == 0 {
		return invalid("contents: no content to send")
	}
	return nil
}

// userParts 转用户消息的 part：文字、图片照转，函数结果转工具结果；音频、视频、文档上游不支持，换成说明
// （见 kiro 包的转换）。
func (c *converter) userParts(parts []part, i int) ([]kiro.Block, error) {
	var blocks []kiro.Block
	for j, p := range parts {
		path := fmt.Sprintf("contents.%d.parts.%d", i, j)
		switch {
		case p.FunctionResponse != nil:
			b, err := c.functionResponse(p.FunctionResponse, path)
			if err != nil {
				return nil, err
			}
			if b != nil {
				blocks = append(blocks, *b)
			}
		case p.InlineData != nil:
			b, err := inlineBlock(p.InlineData, path)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, b)
		case p.FileData != nil:
			b, err := fileBlock(p.FileData, path)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, b)
		case p.Thought:
			// 用户消息里的思考没有意义，去掉
		case p.FunctionCall != nil:
			c.drop("functionCall in a user content")
		case len(p.ExecutableCode) > 0 || len(p.CodeExecutionResult) > 0:
			c.drop("code execution part")
		default:
			if t := p.text(); t != "" {
				blocks = append(blocks, kiro.Block{Type: "text", Text: t})
			}
		}
	}
	return blocks, nil
}

// modelParts 转模型消息的 part：文字照转，函数调用转工具调用；带签名的 part 前面补一个思考块，文字取之前的
// thought part（思考摘要），没有时为空（网关省掉过的思考文字由执行层按签名补回）。没有签名的思考去掉，Kiro 回放不了。
func (c *converter) modelParts(parts []part, i int) ([]kiro.Block, error) {
	var blocks []kiro.Block
	var thoughts []string
	flush := func(sig string) {
		if slices.Contains(dummySignatures, sig) {
			return
		}
		if data, ok := strings.CutPrefix(sig, redactedPrefix); ok {
			blocks = append(blocks, kiro.Block{Type: "redacted_thinking", Data: data})
		} else {
			blocks = append(blocks, kiro.Block{Type: "thinking", Thinking: strings.Join(thoughts, ""), Signature: sig})
		}
		thoughts = nil
	}
	for j, p := range parts {
		if p.Thought {
			if t := p.text(); t != "" {
				thoughts = append(thoughts, t)
			}
			if p.ThoughtSignature != "" {
				flush(p.ThoughtSignature)
			}
			continue
		}
		if p.ThoughtSignature != "" {
			flush(p.ThoughtSignature)
		}
		switch {
		case p.FunctionCall != nil:
			fc := p.FunctionCall
			if fc.Name == "" {
				return nil, invalid("contents.%d.parts.%d.functionCall.name: field required", i, j)
			}
			input, ok := toolInput(fc.Args)
			if !ok {
				c.drop("functionCall args that are not a JSON object")
			}
			blocks = append(blocks, kiro.Block{Type: "tool_use", ID: fc.ID, Name: fc.Name, Input: input})
		case p.InlineData != nil, p.FileData != nil:
			c.drop("media in a model content")
		case p.FunctionResponse != nil:
			c.drop("functionResponse in a model content")
		case len(p.ExecutableCode) > 0 || len(p.CodeExecutionResult) > 0:
			c.drop("code execution part")
		default:
			if t := p.text(); t != "" {
				blocks = append(blocks, kiro.Block{Type: "text", Text: t})
			}
		}
	}
	if len(thoughts) > 0 {
		c.drop("thought parts without a thought signature")
	}
	return blocks, nil
}

// toolInput 取函数调用的参数：要是 JSON 对象，缺省时是空对象；不是对象时用空对象并返回 false（调用方记下）。
func toolInput(raw json.RawMessage) (json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage("{}"), true
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return json.RawMessage("{}"), false
	}
	return raw, true
}

// mediaBlock 按 MIME 类型给出上游不支持的媒体的占位块（kiro 包换成一句说明）。
func mediaBlock(mime string) kiro.Block {
	switch {
	case strings.HasPrefix(mime, "audio/"):
		return kiro.Block{Type: "audio"}
	case strings.HasPrefix(mime, "video/"):
		return kiro.Block{Type: "video"}
	}
	return kiro.Block{Type: "document"}
}

// inlineBlock 转 inlineData：图片转 base64 图片，其它媒体换成占位块。
func inlineBlock(b *blob, path string) (kiro.Block, error) {
	mime := strings.ToLower(strings.TrimSpace(b.MimeType))
	if b.Data == "" {
		return kiro.Block{}, invalid("%s.inlineData.data: field required", path)
	}
	if strings.HasPrefix(mime, "image/") {
		return kiro.Block{Type: "image", Source: &kiro.Source{Type: "base64", MediaType: mime, Data: b.Data}}, nil
	}
	return mediaBlock(mime), nil
}

// fileBlock 转 fileData：http(s) 地址的图片（或没写 MIME 类型的）转图片地址（远程图片内联开着时由网关下载），
// 其它媒体换成占位块；Files API 上传的文件网关取不到，返回 400。
func fileBlock(f *fileData, path string) (kiro.Block, error) {
	uri := strings.TrimSpace(f.FileURI)
	mime := strings.ToLower(strings.TrimSpace(f.MimeType))
	lower := strings.ToLower(uri)
	switch {
	case uri == "":
		return kiro.Block{}, invalid("%s.fileData.fileUri: field required", path)
	case strings.Contains(lower, "generativelanguage.googleapis.com/") && strings.Contains(lower, "/files/"):
		return kiro.Block{}, invalid("%s.fileData.fileUri: uploaded files (Files API) are not supported, send inlineData instead", path)
	case !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://"):
		return kiro.Block{}, invalid("%s.fileData.fileUri: must be an http(s) URL", path)
	case mime == "" || strings.HasPrefix(mime, "image/"):
		return kiro.Block{Type: "image", Source: &kiro.Source{Type: "url", URL: uri}}, nil
	}
	return mediaBlock(mime), nil
}

// functionResponse 转函数结果：response 只有 output（或 result、error）一个字符串时用这个字符串，否则用整个
// response 的 JSON；只有 error 时标成出错。parts 里的图片放进工具结果。没对上任何函数调用的结果（没有 id）去掉，
// 上游也不收。
func (c *converter) functionResponse(fr *functionResponse, path string) (*kiro.Block, error) {
	if fr.ID == "" {
		c.drop("functionResponse without a matching functionCall")
		return nil, nil
	}
	text, isErr := responseText(fr.Response)
	var media []kiro.Block
	for k := range fr.Parts {
		p := &fr.Parts[k]
		var b kiro.Block
		var err error
		switch {
		case p.InlineData != nil:
			b, err = inlineBlock(p.InlineData, fmt.Sprintf("%s.functionResponse.parts.%d", path, k))
		case p.FileData != nil:
			b, err = fileBlock(p.FileData, fmt.Sprintf("%s.functionResponse.parts.%d", path, k))
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		media = append(media, b)
	}
	var result json.RawMessage
	if len(media) == 0 {
		result, _ = json.Marshal(text)
	} else {
		blocks := append([]kiro.Block{{Type: "text", Text: text}}, media...)
		result, _ = json.Marshal(blocks)
	}
	return &kiro.Block{Type: "tool_result", ToolUseID: fr.ID, ResultContent: result, IsError: isErr}, nil
}

func responseText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return string(raw), false
	}
	_, hasOutput := obj["output"]
	_, hasErr := obj["error"]
	isErr := hasErr && !hasOutput
	if len(obj) == 1 {
		for k, v := range obj {
			var s string
			if (k == "output" || k == "result" || k == "error") && json.Unmarshal(v, &s) == nil {
				return s, isErr
			}
		}
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw), isErr
	}
	return buf.String(), isErr
}

// tools 转 functionDeclarations。内置工具（Google 搜索、代码执行、网址上下文等）上游没有对应，去掉。
func (c *converter) tools(tools []tool) error {
	for i, t := range tools {
		for _, name := range t.builtin {
			c.drop("tool " + name)
		}
		for j, fd := range t.FunctionDeclarations {
			if fd.Name == "" {
				return invalid("tools.%d.functionDeclarations.%d.name: field required", i, j)
			}
			schema, err := parameters(fd)
			if err != nil {
				return invalid("tools.%d.functionDeclarations.%d.parameters: %s", i, j, err)
			}
			c.out.Tools = append(c.out.Tools, kiro.Tool{Name: fd.Name, Description: fd.Description, InputSchema: schema})
		}
	}
	return nil
}

// parameters 取函数的参数 schema：parametersJsonSchema 照用；parameters 是 Gemini 的 Schema，转成 JSON Schema
// （见 jsonSchema）。都没有时是空对象。
func parameters(fd functionDeclaration) (json.RawMessage, error) {
	if raw := bytes.TrimSpace(fd.ParametersJSONSchema); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		return raw, nil
	}
	raw := bytes.TrimSpace(fd.Parameters)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return json.Marshal(jsonSchema(v))
}

// jsonSchema 把 Gemini 的 Schema 转成 JSON Schema：类型名改小写（OBJECT → object），键名改 camelCase，去掉
// JSON Schema 没有的 nullable、propertyOrdering、example。只在 schema 这一层处理，properties 里的属性名不动。
func jsonSchema(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	for k, val := range m {
		switch key := snakeToCamel(k); key {
		case "type":
			if s, ok := val.(string); ok {
				if s = strings.ToLower(s); s == "" || s == "type_unspecified" {
					continue
				}
				val = s
			}
			out[key] = val
		case "nullable", "propertyOrdering", "example":
		case "properties":
			if props, ok := val.(map[string]any); ok {
				conv := make(map[string]any, len(props))
				for name, p := range props {
					conv[name] = jsonSchema(p)
				}
				val = conv
			}
			out[key] = val
		case "items":
			out[key] = jsonSchema(val)
		case "anyOf":
			if list, ok := val.([]any); ok {
				conv := make([]any, len(list))
				for i, item := range list {
					conv[i] = jsonSchema(item)
				}
				val = conv
			}
			out[key] = val
		default:
			out[key] = val
		}
	}
	return out
}

// toolChoice 把 functionCallingConfig 换成 Messages 的 tool_choice：AUTO、VALIDATED → auto，NONE → none，ANY → any
// （只允许一个函数时 → tool）。上游不收这个字段，只给提示缓存的模拟用。
func toolChoice(tc *toolConfig) json.RawMessage {
	if tc == nil || tc.FunctionCallingConfig == nil {
		return nil
	}
	fc := tc.FunctionCallingConfig
	switch strings.ToUpper(strings.TrimSpace(fc.Mode)) {
	case "", "MODE_UNSPECIFIED", "AUTO", "VALIDATED":
		return json.RawMessage(`{"type":"auto"}`)
	case "NONE":
		return json.RawMessage(`{"type":"none"}`)
	case "ANY":
		if len(fc.AllowedFunctionNames) == 1 {
			out, _ := json.Marshal(map[string]string{"type": "tool", "name": fc.AllowedFunctionNames[0]})
			return out
		}
		return json.RawMessage(`{"type":"any"}`)
	}
	return nil
}

// thinking 转 thinkingConfig：thinkingLevel（minimal 按 low）或 thinkingBudget（0 关掉思考，-1 由模型决定，正数按
// 预算换算强度，见 kiro 包）设思考强度；只写了 includeThoughts 时按默认强度思考。includeThoughts 决定回不回思考文字：
// 不回时只给签名（思考文字由执行层留着，下一轮补回）。
func thinking(out *kiro.MessagesRequest, tc *thinkingConfig) error {
	if tc == nil {
		return nil
	}
	display := "omitted"
	if tc.IncludeThoughts != nil && *tc.IncludeThoughts {
		display = "summarized"
	}
	switch level := strings.ToLower(strings.TrimSpace(tc.ThinkingLevel)); level {
	case "", "thinking_level_unspecified":
	case "minimal", "low", "medium", "high":
		if level == "minimal" {
			level = "low"
		}
		out.Thinking = &kiro.Thinking{Type: "adaptive", Display: display}
		out.OutputConfig = &kiro.OutputConfig{Effort: level}
		return nil
	default:
		return invalid("generationConfig.thinkingConfig.thinkingLevel: must be one of minimal, low, medium, high")
	}
	switch b := tc.ThinkingBudget; {
	case b != nil && *b == 0:
		out.Thinking = &kiro.Thinking{Type: "disabled"}
		out.OutputConfig = &kiro.OutputConfig{Effort: "none"}
	case b != nil && *b > 0:
		out.Thinking = &kiro.Thinking{Type: "enabled", BudgetTokens: *b, Display: display}
	case b != nil, display == "summarized":
		out.Thinking = &kiro.Thinking{Type: "adaptive", Display: display}
	}
	return nil
}

// pendingCall 是还没收到结果的函数调用。call 是网关补过 id 的调用（结果自带 id 时回填），客户端给了 id 的为 nil。
type pendingCall struct {
	name, id string
	call     *functionCall
}

// assignCallIDs 给缺 id 的函数调用补上 id，再把函数结果配到还没回应的调用上（Claude 的工具调用和结果要靠 id 对上，
// Gemini 的客户端通常不带 id）：缺 id 的结果先按名字、再按顺序配；结果自带 id 但对不上任何调用的，是调用缺 id、
// 结果带 id，把这个 id 回填给补过 id 的调用。客户端给了 id 的调用不改。补出的 id 由第一条消息和序号派生，同一段
// 历史每次补出的 id 相同，提示缓存的模拟和上游的历史都不受影响。
func assignCallIDs(contents []content) {
	seed, _ := json.Marshal(contents[0])
	var pending []pendingCall
	known := map[string]bool{}
	n := 0
	for i := range contents {
		for j := range contents[i].Parts {
			p := &contents[i].Parts[j]
			if fc := p.FunctionCall; fc != nil && contents[i].Role == "model" {
				pc := pendingCall{name: fc.Name, id: fc.ID}
				if pc.id == "" {
					n++
					pc.id = callID(seed, n)
					pc.call = fc
					fc.ID = pc.id
				}
				known[pc.id] = true
				pending = append(pending, pc)
			}
			if fr := p.FunctionResponse; fr != nil {
				pending = matchResponse(fr, pending, known)
			}
		}
	}
}

// matchResponse 给函数结果配上调用的 id，返回剩下还没回应的调用。
func matchResponse(fr *functionResponse, pending []pendingCall, known map[string]bool) []pendingCall {
	if fr.ID != "" {
		for i, pc := range pending {
			if pc.id == fr.ID {
				return slices.Delete(pending, i, i+1)
			}
		}
		if known[fr.ID] {
			return pending
		}
		idx := -1
		for i, pc := range pending {
			if pc.call == nil {
				continue
			}
			if idx < 0 {
				idx = i
			}
			if pc.name == fr.Name {
				idx = i
				break
			}
		}
		if idx < 0 {
			return pending
		}
		pending[idx].call.ID = fr.ID
		known[fr.ID] = true
		return slices.Delete(pending, idx, idx+1)
	}
	if len(pending) == 0 {
		return pending
	}
	idx := 0
	for i, pc := range pending {
		if pc.name == fr.Name {
			idx = i
			break
		}
	}
	fr.ID = pending[idx].id
	return slices.Delete(pending, idx, idx+1)
}

func callID(seed []byte, n int) string {
	sum := sha256.Sum256(fmt.Appendf(append([]byte(nil), seed...), "\x00%d", n))
	return "toolu_" + hex.EncodeToString(sum[:12])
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
