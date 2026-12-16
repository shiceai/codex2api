// Package convert 是入站转换的公共部分：读中间格式（OpenAI Responses）的最终响应和流式事件，补回推理（见 Replay），
// 以及各入站转换都用到的小工具（工具参数的 JSON Schema 清理、调用 ID 缩短、生成响应 ID）。各入站的转换在按方向命名的子包里
// （chat2responses、anthropic2responses）。
package convert

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// Response 是 Responses 的响应对象里转换要用的部分。
type Response struct {
	ID                string `json:"id"`
	CreatedAt         int64  `json:"created_at"`
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []Item `json:"output"`
	Usage  *Usage `json:"usage"`
}

// IncompleteReason 返回没完成的原因（如 max_output_tokens、content_filter），完成了时为空。
func (r *Response) IncompleteReason() string {
	if r.IncompleteDetails == nil {
		return ""
	}
	return r.IncompleteDetails.Reason
}

// Item 是一个输出项：message（正文）、reasoning（思考摘要和加密的思考内容）、function_call、custom_tool_call 等。
type Item struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Role    string `json:"role"`
	Content []Part `json:"content"`
	// Summary 是 reasoning 的摘要（summary_text），EncryptedContent 是加密的思考内容（请求带
	// include: reasoning.encrypted_content 时才有），下一轮原样带回去上游能接着之前的思考。
	Summary          []Part `json:"summary"`
	EncryptedContent string `json:"encrypted_content"`
	// function_call 的调用 ID、工具名和参数（JSON 字符串）；custom_tool_call 的输入在 Input。
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Input     string `json:"input"`
	// Action 是 web_search_call 的动作：search（搜索）、open_page（打开网页）、find_in_page（页内查找）。
	Action *struct {
		Type string `json:"type"`
	} `json:"action"`
}

// IsWebSearch 报告输出项是不是一次联网搜索：动作是搜索的 web_search_call，打开网页、页内查找不算（同用量记的次数）。
func (it *Item) IsWebSearch() bool {
	return it.Type == "web_search_call" && it.Action != nil && it.Action.Type == "search"
}

// WebSearches 数输出项里的联网搜索（见 IsWebSearch）。
func WebSearches(items []Item) int64 {
	var n int64
	for i := range items {
		if items[i].IsWebSearch() {
			n++
		}
	}
	return n
}

// Part 是 message 的内容（output_text、refusal）或 reasoning 的摘要（summary_text）。
type Part struct {
	Type        string       `json:"type"`
	Text        string       `json:"text"`
	Refusal     string       `json:"refusal"`
	Annotations []Annotation `json:"annotations"`
}

// Annotation 是正文里的引用（联网搜索的 url_citation）。
type Annotation struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// Usage 是 Responses 的用量。
type Usage struct {
	InputTokens        int64 `json:"input_tokens"`
	InputTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// Cached 返回输入里读缓存的部分。
func (u *Usage) Cached() int64 {
	if u == nil || u.InputTokensDetails == nil {
		return 0
	}
	return u.InputTokensDetails.CachedTokens
}

// CacheWrite 返回输入里写缓存的部分（和读缓存不重叠）。
func (u *Usage) CacheWrite() int64 {
	if u == nil || u.InputTokensDetails == nil {
		return 0
	}
	return u.InputTokensDetails.CacheWriteTokens
}

// Reasoning 返回输出里思考的部分。
func (u *Usage) Reasoning() int64 {
	if u == nil || u.OutputTokensDetails == nil {
		return 0
	}
	return u.OutputTokensDetails.ReasoningTokens
}

// ParseResponse 解析 Responses 的响应对象（执行层非流式返回的）。
func ParseResponse(raw []byte) (*Response, error) {
	var r Response
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("convert: invalid response object: %w", err)
	}
	return &r, nil
}

// Event 是 Responses 流式事件里转换要用的字段。
type Event struct {
	Type         string    `json:"type"`
	Response     *Response `json:"response"`
	OutputIndex  int       `json:"output_index"`
	ContentIndex int       `json:"content_index"`
	SummaryIndex int       `json:"summary_index"`
	ItemID       string    `json:"item_id"`
	Item         *Item     `json:"item"`
	Delta        string    `json:"delta"`
	// Annotation 是 response.output_text.annotation.added 带的引用。
	Annotation *Annotation `json:"annotation"`
}

// ParseEvent 解析一个流式事件（SSE data 的内容）。
func ParseEvent(data []byte) (*Event, error) {
	var e Event
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	return &e, nil
}

// Marshal 把转换结果编成 JSON，不转义 <、>、&（工具参数、正文原样）。
func Marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// NewID 生成响应 ID：前缀加 24 位十六进制随机数。
func NewID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// callIDLimit 是 Responses 调用 ID（call_id）的长度上限。
const callIDLimit = 64

// ShortID 把超过上限的调用 ID 缩短成"前缀_哈希"，同一个 ID 总是缩成同一个，调用和它的结果对得上。
func ShortID(id string) string {
	if len(id) <= callIDLimit {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	return id[:callIDLimit-len(suffix)] + suffix
}

// emptySchema 是没给参数定义的工具用的 JSON Schema。
var emptySchema = json.RawMessage(`{"type":"object","properties":{}}`)

// NormalizeSchema 把客户端给的工具参数定义整理成上游收的 JSON Schema：去掉 $schema、$id 这类方言声明，去掉上游
// 正则引擎不支持的 Unicode 属性转义（\p{…}）的 pattern；顶层没写类型时补 object，object 没有 properties 时补空的。
// 解析不了或为空时用空的 object。
func NormalizeSchema(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return emptySchema
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || root == nil {
		return emptySchema
	}
	cleanSchema(root)
	isObject := false
	switch t := root["type"].(type) {
	case nil:
		root["type"] = "object"
		isObject = true
	case string:
		if t == "" {
			root["type"] = "object"
		}
		isObject = t == "" || t == "object"
	case []any:
		for _, v := range t {
			if v == "object" {
				isObject = true
			}
		}
	}
	if _, ok := root["properties"]; isObject && !ok {
		root["properties"] = map[string]any{}
	}
	return Marshal(root)
}

// cleanSchema 递归去掉 $schema、$id 和带 Unicode 属性转义的 pattern（patternProperties 的键同理）。按 Schema 的结构
// 走：properties 这类"名字 → 子 Schema"的表只进子 Schema（属性名不当关键字），enum、default 这类数据不动。
func cleanSchema(v any) {
	switch s := v.(type) {
	case map[string]any:
		delete(s, "$schema")
		delete(s, "$id")
		if p, ok := s["pattern"].(string); ok && unicodePropertyEscape(p) {
			delete(s, "pattern")
		}
		if pp, ok := s["patternProperties"].(map[string]any); ok {
			for k := range pp {
				if unicodePropertyEscape(k) {
					delete(pp, k)
				}
			}
		}
		for k, sub := range s {
			switch k {
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				if m, ok := sub.(map[string]any); ok {
					for _, ss := range m {
						cleanSchema(ss)
					}
				}
			case "enum", "const", "default", "examples", "example":
			default:
				cleanSchema(sub)
			}
		}
	case []any:
		for _, sub := range s {
			cleanSchema(sub)
		}
	}
}

func unicodePropertyEscape(pattern string) bool {
	return strings.Contains(pattern, `\p{`) || strings.Contains(pattern, `\P{`)
}
