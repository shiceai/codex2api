package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"io"
	"sort"
	"strconv"

	"github.com/tidwall/gjson"
)

// 增量续接：HTTP 客户端每次发完整的对话历史，同一条 WebSocket 连接上，这次的历史以上一次的输入加上一次的输出开头、
// 并且决定续接的设置（模型、工具、推理等）相同时，只发新增的部分，带上上一次的响应 ID（previous_response_id）；
// 上游在连接里记着上一次的响应（store=false 也行），和官方 CLI 在 WebSocket 上的做法一样（实抓：第二个请求起带
// previous_response_id，input 只有新增的条目）。
//
// 比较的是条目的摘要，按官方客户端解析后回传的样子取字段（上游 JSON 里客户端不保留的字段不比较），对象的键不论顺序。
// 摘要只在进程内、同一条连接上比较。

// contProperties 是决定能不能续接的请求字段（和官方客户端判断请求设置变没变的字段相同）。
var contProperties = []string{"model", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream",
	"include", "service_tier", "prompt_cache_key", "prompt_cache_options", "text"}

// continuation 是一条连接上的续接状态，只由持有连接的一方读写。
type continuation struct {
	latest string   // 上一次完整结束的响应 ID
	hist   *history // 上一次的输入和输出的摘要；对不上时为 nil
	// prewarm 表示上一次是预热（generate 为 false）：下一个请求照官方 CLI 带上预热的响应 ID、输入照发完整的（实抓：
	// 预热之后的第一个请求 previous_response_id 指向预热，input 是完整的）。
	prewarm bool
}

type history struct {
	input prefix // 上一次请求的全部输入
	total prefix // 输入加上已观察到的输出
	added int    // 收到的 response.output_item.added 个数
}

// prefix 是一串条目的摘要：条数和逐条链起来的 SHA-256。
type prefix struct {
	count  int
	digest [32]byte
}

func (p *prefix) push(item any, input bool) {
	h := sha256.New()
	h.Write(p.digest[:])
	d := digester{h}
	d.item(item, input)
	h.Sum(p.digest[:0])
	p.count++
}

// begin 在发出请求前调用：body 是要发的请求体（已改写），conversation 是对话标识。能续接时就地去掉已发过的条目、
// 写上 previous_response_id，continued 为 true。返回这次请求之后的状态（之后由 observe 更新）。
// 客户端自己带了 previous_response_id、store 为 true 或 generate 为 false（预热）时不续接，状态清空。
func (s continuation) begin(body map[string]any, conversation string) (next continuation, continued bool) {
	if body["store"] == true || body["previous_response_id"] != nil {
		return continuation{}, false
	}
	if body["generate"] == false {
		return continuation{prewarm: true}, false
	}
	items, ok := body["input"].([]any)
	if !ok {
		return continuation{}, false
	}
	if s.prewarm && s.latest != "" {
		body["previous_response_id"] = s.latest
		continued = true
	}
	input := prefix{digest: propertiesDigest(body, conversation)}
	cut := 0
	if s.hist != nil {
		cut = min(s.hist.total.count, len(items))
	}
	for _, it := range items[:cut] {
		input.push(it, true)
	}
	reuse := s.hist != nil && s.hist.total == input
	for _, it := range items[cut:] {
		input.push(it, true)
	}
	if reuse && s.latest != "" && cut < len(items) {
		body["input"] = append([]any(nil), items[cut:]...)
		body["previous_response_id"] = s.latest
		continued = true
	}
	return continuation{hist: &history{input: input, total: input}}, continued
}

// observe 按上游的事件更新状态：逐条记下输出项，完整结束时记下响应 ID；输出项对不上、响应没完成时清掉历史。
func (s *continuation) observe(typ string, data []byte) {
	if h := s.hist; h != nil {
		switch typ {
		case "response.output_item.added":
			h.added++
		case "response.output_item.done":
			var v struct {
				OutputIndex *int64 `json:"output_index"`
				Item        any    `json:"item"`
			}
			_ = decodeNumbers(data, &v)
			_, isObj := v.Item.(map[string]any)
			if isObj && v.OutputIndex != nil && *v.OutputIndex == int64(h.total.count-h.input.count) {
				h.total.push(v.Item, false)
			} else {
				s.hist = nil
			}
		case "response.completed":
			var v struct {
				Response struct {
					Output []any `json:"output"`
				} `json:"response"`
			}
			_ = decodeNumbers(data, &v)
			observed := h.total.count - h.input.count
			if out := v.Response.Output; len(out) > 0 {
				if len(out) < max(h.added, observed) {
					s.hist = nil
				} else {
					h.total = h.input
					for _, it := range out {
						h.total.push(it, false)
					}
				}
			} else if observed < h.added {
				s.hist = nil
			}
		case "response.incomplete":
			s.hist = nil
		}
	}
	if typ == "response.completed" {
		s.latest = gjson.GetBytes(data, "response.id").String()
	}
}

// decodeNumbers 解 JSON，数字保留原文（json.Number）。
func decodeNumbers(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

// propertiesDigest 是续接链的起点：对话标识和决定续接的请求字段。
func propertiesDigest(body map[string]any, conversation string) [32]byte {
	h := sha256.New()
	d := digester{h}
	d.str(conversation)
	for _, f := range contProperties {
		d.raw(body[f])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// shape 是摘要按哪种结构取字段（对应官方客户端的条目及其嵌套结构）。
type shape uint8

const (
	shapeItem shape = iota
	shapeContent
	shapeAgentContent
	shapeToolOutput
	shapeSummary
	shapeReasoningContent
	shapeWebSearchAction
	shapeShellAction
	shapeConfigReasoning
)

// shapeFields 返回某种结构、某个类型的条目参与比较的字段；不认识的类型 ok 为 false（按原值比较）。
// 字段取自官方 Codex CLI 0.174.0 的 ResponseItem 及其嵌套结构。
func shapeFields(s shape, kind string, v map[string]any) (fields []string, ok bool) {
	switch s {
	case shapeItem:
		switch kind {
		case "additional_tools":
			return []string{"id", "role", "tools"}, true
		case "message":
			return []string{"encrypted_content", "status", "id", "role", "content", "phase"}, true
		case "agent_message":
			return []string{"id", "author", "recipient", "content"}, true
		case "reasoning":
			return []string{"id", "summary", "content", "encrypted_content"}, true
		case "local_shell_call":
			return []string{"encrypted_content", "id", "call_id", "status", "action"}, true
		case "function_call":
			return []string{"encrypted_content", "status", "id", "name", "namespace", "arguments",
				"encrypted_function_args", "call_id"}, true
		case "tool_search_call":
			return []string{"encrypted_content", "id", "call_id", "status", "execution", "arguments"}, true
		case "function_call_output":
			return []string{"id", "call_id", "name", "namespace", "output"}, true
		case "custom_tool_call":
			return []string{"encrypted_content", "id", "status", "call_id", "name", "namespace", "input"}, true
		case "custom_tool_call_output":
			return []string{"id", "call_id", "name", "output"}, true
		case "tool_search_output":
			return []string{"id", "call_id", "status", "execution", "tools"}, true
		case "web_search_call":
			return []string{"encrypted_content", "id", "status", "action"}, true
		case "image_generation_call":
			return []string{"encrypted_content", "id", "status", "revised_prompt", "result"}, true
		case "compaction", "compaction_summary", "context_compaction":
			return []string{"id", "encrypted_content"}, true
		case "configuration_update":
			return []string{"reasoning"}, true
		case "compaction_trigger":
			return []string{}, true
		}
	case shapeContent, shapeAgentContent, shapeToolOutput:
		switch {
		case kind == "input_text":
			return []string{"text"}, true
		case kind == "output_text" && s == shapeContent:
			return []string{"text", "annotations", "logprobs"}, true
		case kind == "encrypted_content" && s != shapeContent:
			return []string{"encrypted_content"}, true
		case kind == "input_image" && s != shapeAgentContent:
			if _, isStr := v["image_url"].(string); isStr {
				return []string{"image_url", "detail"}, true
			}
			return []string{"file_id", "detail"}, true
		case kind == "input_audio" && s != shapeAgentContent:
			if _, isStr := v["audio_url"].(string); isStr {
				return []string{"audio_url"}, true
			}
			return []string{"file_id"}, true
		}
	case shapeSummary:
		if kind == "summary_text" {
			return []string{"text"}, true
		}
	case shapeReasoningContent:
		if kind == "reasoning_text" || kind == "text" {
			return []string{"text"}, true
		}
	case shapeWebSearchAction:
		switch kind {
		case "search":
			return []string{"query", "queries"}, true
		case "open_page":
			return []string{"url"}, true
		case "find_in_page":
			return []string{"url", "pattern"}, true
		}
	case shapeShellAction:
		if kind == "exec" {
			return []string{"command", "timeout_ms", "working_directory", "env", "user"}, true
		}
	case shapeConfigReasoning:
		return []string{"effort"}, true
	}
	return nil, false
}

// childShape 是条目里某个字段按哪种结构比较；ok 为 false 时按原值比较。
func childShape(kind, field string) (shape, bool) {
	switch {
	case kind == "message" && field == "content":
		return shapeContent, true
	case kind == "agent_message" && field == "content":
		return shapeAgentContent, true
	case kind == "reasoning" && field == "summary":
		return shapeSummary, true
	case kind == "reasoning" && field == "content":
		return shapeReasoningContent, true
	case (kind == "function_call_output" || kind == "custom_tool_call_output") && field == "output":
		return shapeToolOutput, true
	case kind == "web_search_call" && field == "action":
		return shapeWebSearchAction, true
	case kind == "local_shell_call" && field == "action":
		return shapeShellAction, true
	case kind == "configuration_update" && field == "reasoning":
		return shapeConfigReasoning, true
	}
	return 0, false
}

// digester 把 JSON 值写进摘要：每种值带类型标记，字符串带长度，对象的键排序。
type digester struct{ h hash.Hash }

func (d digester) tag(b byte) { d.h.Write([]byte{b}) }

func (d digester) num(n int) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n))
	d.h.Write(b[:])
}

func (d digester) str(s string) {
	d.num(len(s))
	_, _ = io.WriteString(d.h, s)
}

// raw 按原值写。
func (d digester) raw(v any) {
	switch x := v.(type) {
	case nil:
		d.tag('n')
	case bool:
		if x {
			d.tag('t')
		} else {
			d.tag('f')
		}
	case json.Number:
		d.tag('#')
		d.str(string(x))
	case float64:
		d.tag('#')
		d.str(strconv.FormatFloat(x, 'g', -1, 64))
	case string:
		d.tag('s')
		d.str(x)
	case []any:
		d.tag('[')
		d.num(len(x))
		for _, it := range x {
			d.raw(it)
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d.tag('{')
		d.num(len(keys))
		for _, k := range keys {
			d.str(k)
			d.raw(x[k])
		}
	default:
		d.tag('?')
	}
}

// shaped 按结构 s 写：认识的类型只写参与比较的字段，不认识的类型和非对象按原值写。
func (d digester) shaped(v any, s shape) {
	if list, ok := v.([]any); ok && s != shapeItem {
		d.tag(0)
		d.num(len(list))
		for _, it := range list {
			d.shaped(it, s)
		}
		return
	}
	obj, isObj := v.(map[string]any)
	kind, _ := obj["type"].(string)
	switch {
	case s == shapeItem && kind == "compaction_summary":
		kind = "compaction"
	case s == shapeConfigReasoning:
		kind = ""
	}
	var fields []string
	known := false
	if isObj {
		fields, known = shapeFields(s, kind, obj)
	}
	if !known {
		d.tag(1)
		d.raw(v)
		return
	}
	d.tag(2)
	d.str(kind)
	for _, f := range fields {
		child := obj[f]
		if s != shapeItem {
			d.raw(child)
			continue
		}
		if kind == "reasoning" && f == "content" && child == nil {
			child = []any{} // 空的 reasoning.content 官方序列化时省略
		}
		if cs, ok := childShape(kind, f); ok {
			d.shaped(child, cs)
		} else {
			d.raw(child)
		}
	}
}

// item 写一个历史条目。客户端回传的条目另外比较宿主记下的工具结果（internal_chat_message_metadata_passthrough），
// 上游输出的条目没有这部分。
func (d digester) item(v any, input bool) {
	d.shaped(v, shapeItem)
	obj, _ := v.(map[string]any)
	kind, _ := obj["type"].(string)
	if obj == nil {
		return
	}
	if _, ok := shapeFields(shapeItem, kind, obj); !ok ||
		kind == "additional_tools" || kind == "configuration_update" || kind == "compaction_trigger" {
		return
	}
	if input {
		meta, _ := obj["internal_chat_message_metadata_passthrough"].(map[string]any)
		calls, _ := meta["executed_tool_calls"].([]any)
		for i, c := range calls {
			call, _ := c.(map[string]any)
			if res, ok := call["tool_result_metadata"]; ok {
				d.tag('t')
				d.num(i)
				d.raw(call["name"])
				d.raw(call["arguments"])
				d.raw(res)
			}
		}
	}
	d.tag('f')
}
