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
// 摘要只在进程内、同一条连接上比较。续接不上时说明原因（见 contMiss）。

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
	// lost 表示上一次的输出没有记全（输出项对不上、响应没完成），hist 因此为 nil。
	lost bool
	// others 是上一次请求里不决定续接的顶层字段（见 otherFields），只用来说明这次哪些变了（见 drift）；连接上还没有
	// 过请求时为 nil。
	others []fieldMark
}

type history struct {
	input prefix // 上一次请求的全部输入
	total prefix // 输入加上已观察到的输出
	added int    // 收到的 response.output_item.added 个数
	// props 是对话标识和决定续接的请求字段逐个的摘要，marks 是 total 里逐条条目的摘要：续接不上时用来说明原因。
	props [][32]byte
	marks []itemMark
}

// pushOutput 记下上游的一个输出项。
func (h *history) pushOutput(item any) {
	d := itemDigest(item, false)
	h.total.push(d)
	h.marks = append(h.marks, itemMark{kind: itemKind(item), digest: d, fields: fieldMarks(item, false)})
}

// prefix 是一串条目的摘要：条数和逐条摘要链起来的 SHA-256。
type prefix struct {
	count  int
	digest [32]byte
}

// push 接上一条条目的摘要（见 itemDigest）。
func (p *prefix) push(item [32]byte) {
	h := sha256.New()
	h.Write(p.digest[:])
	h.Write(item[:])
	h.Sum(p.digest[:0])
	p.count++
}

// itemDigest 是一条历史条目的摘要（见 digester.item）。
func itemDigest(item any, input bool) [32]byte {
	h := sha256.New()
	digester{h}.item(item, input)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// begin 在发出请求前调用：body 是要发的请求体（已改写），conversation 是对话标识。能续接时就地去掉已发过的条目、
// 写上 previous_response_id，continued 为 true。返回这次请求之后的状态（之后由 observe 更新）。
// 客户端自己带了 previous_response_id、store 为 true 或 generate 为 false（预热）时不续接，状态清空。
// 连接上一次完整结束了、这次却续接不上时 miss 说明原因。
func (s continuation) begin(body map[string]any, conversation string) (next continuation, continued bool, miss *contMiss) {
	others := otherFields(body)
	defer func() { next.others = others }()
	if body["store"] == true || body["previous_response_id"] != nil {
		return continuation{}, false, nil
	}
	if body["generate"] == false {
		return continuation{prewarm: true}, false, nil
	}
	items, ok := body["input"].([]any)
	if !ok {
		return continuation{}, false, nil
	}
	if s.prewarm && s.latest != "" {
		body["previous_response_id"] = s.latest
		continued = true
	}
	props := propertyDigests(body, conversation)
	marks := make([]itemMark, len(items))
	for i, it := range items {
		marks[i] = itemMark{kind: itemKind(it), digest: itemDigest(it, true)}
	}
	input := chainStart(props)
	cut := 0
	if s.hist != nil {
		cut = min(s.hist.total.count, len(items))
	}
	for _, m := range marks[:cut] {
		input.push(m.digest)
	}
	reuse := s.hist != nil && s.hist.total == input
	for _, m := range marks[cut:] {
		input.push(m.digest)
	}
	switch {
	case reuse && s.latest != "" && cut < len(items):
		body["input"] = append([]any(nil), items[cut:]...)
		body["previous_response_id"] = s.latest
		continued = true
	case s.latest != "" && !s.prewarm:
		miss = s.explain(props, items, marks)
	}
	return continuation{hist: &history{input: input, total: input, props: props, marks: marks}}, continued, miss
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
				h.pushOutput(v.Item)
			} else {
				s.drop()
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
					s.drop()
				} else {
					h.total = h.input
					h.marks = h.marks[:h.input.count]
					for _, it := range out {
						h.pushOutput(it)
					}
				}
			} else if observed < h.added {
				s.drop()
			}
		case "response.incomplete":
			s.drop()
		}
	}
	if typ == "response.completed" {
		s.latest = gjson.GetBytes(data, "response.id").String()
	}
}

// drop 清掉历史：上一次的输出没有记全，下一个请求续接不上。
func (s *continuation) drop() {
	s.hist, s.lost = nil, true
}

// decodeNumbers 解 JSON，数字保留原文（json.Number）。
func decodeNumbers(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

// propertyDigests 是对话标识和决定续接的请求字段逐个的摘要（第一个是对话标识，之后按 contProperties 的顺序）。
func propertyDigests(body map[string]any, conversation string) [][32]byte {
	out := make([][32]byte, 1+len(contProperties))
	sum := func(i int, write func(d digester)) {
		h := sha256.New()
		write(digester{h})
		h.Sum(out[i][:0])
	}
	sum(0, func(d digester) { d.str(conversation) })
	for i, f := range contProperties {
		sum(i+1, func(d digester) { d.raw(body[f]) })
	}
	return out
}

// chainStart 是续接链的起点：对话标识和决定续接的请求字段。
func chainStart(props [][32]byte) prefix {
	h := sha256.New()
	for _, p := range props {
		h.Write(p[:])
	}
	var p prefix
	h.Sum(p.digest[:0])
	return p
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
		if s != shapeItem {
			d.raw(obj[f])
			continue
		}
		d.field(kind, f, obj)
	}
}

// field 写条目（类型 kind）里参与比较的一个字段。
func (d digester) field(kind, f string, obj map[string]any) {
	child := obj[f]
	if kind == "reasoning" && f == "content" && child == nil {
		child = []any{} // 空的 reasoning.content 官方序列化时省略
	}
	if cs, ok := childShape(kind, f); ok {
		d.shaped(child, cs)
	} else {
		d.raw(child)
	}
}

// item 写一个历史条目。客户端回传的条目另外比较宿主记下的工具结果（internal_chat_message_metadata_passthrough），
// 上游输出的条目没有这部分。
func (d digester) item(v any, input bool) {
	d.shaped(v, shapeItem)
	obj, _ := v.(map[string]any)
	if obj == nil || !carriesToolResults(obj) {
		return
	}
	if input {
		d.toolResults(obj)
	}
	d.tag('f')
}

// carriesToolResults 判断条目会不会带宿主记下的工具结果（官方客户端比较它的条目类型）。
func carriesToolResults(obj map[string]any) bool {
	kind, _ := obj["type"].(string)
	_, ok := shapeFields(shapeItem, kind, obj)
	return ok && kind != "additional_tools" && kind != "configuration_update" && kind != "compaction_trigger"
}

// toolResults 写条目里宿主记下的工具结果，返回条数。
func (d digester) toolResults(obj map[string]any) int {
	meta, _ := obj[toolResultsField].(map[string]any)
	calls, _ := meta["executed_tool_calls"].([]any)
	n := 0
	for i, c := range calls {
		call, _ := c.(map[string]any)
		if res, ok := call["tool_result_metadata"]; ok {
			d.tag('t')
			d.num(i)
			d.raw(call["name"])
			d.raw(call["arguments"])
			d.raw(res)
			n++
		}
	}
	return n
}
