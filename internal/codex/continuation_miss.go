package codex

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
)

// 续接不上的原因：连接上一次完整结束了，这次客户端发来的历史却和"上一次的输入加上游的输出"对不上，只能带完整历史发。
// 上游拿到客户端版本的历史，和它记着的不一样时会删掉回放的推理（用量里的"丢了推理"），所以说明是哪一条、哪个字段
// 不同；只记类型、字段名和形状（长度、条数、键名），不记内容。

// toolResultsField 是条目里宿主记下的工具结果所在的字段（只比较客户端回传的条目，见 digester.item）。
const toolResultsField = "internal_chat_message_metadata_passthrough"

// itemMark 是历史里一条条目的类型和摘要；上游输出的条目另记参与比较的各字段（见 fieldMarks）。
type itemMark struct {
	kind   string
	digest [32]byte
	fields []fieldMark
}

// fieldMark 是条目里一个字段的摘要和形状（见 describe）。
type fieldMark struct {
	name   string
	digest [32]byte
	desc   string
	// chunks 是字符串按 chunkSize 分段的摘要，用来说明前多少字节相同（只有请求的其他顶层字段记，见 otherFields）。
	chunks []uint64
}

// chunkSize 是字符串分段比较的长度（字节）。
const chunkSize = 256

// contMiss 说明一次续接不上的原因。
type contMiss struct {
	reason string
	// property 是变了的请求字段（reason 为请求设置变了时）。
	property string
	// index 是第一条不同的条目（从 0 起），output 表示它是上一次上游的输出（不是客户端上一次发来的输入）；
	// previous、current 是上一次和这次这个位置的条目类型，fields 是不同的字段及其形状。
	index             int
	output            bool
	previous, current string
	fields            []string
	// count、previousCount 是这次和上一次（输入加输出）的条目数。
	count, previousCount int
}

// attrs 是写日志用的键值。
func (m *contMiss) attrs() []any {
	a := []any{"reason", m.reason, "items", m.count, "previous_items", m.previousCount}
	if m.property != "" {
		a = append(a, "property", m.property)
	}
	if m.previous != "" || m.current != "" {
		a = append(a, "index", m.index, "output", m.output, "previous", m.previous, "current", m.current)
	}
	if len(m.fields) > 0 {
		a = append(a, "fields", strings.Join(m.fields, "；"))
	}
	return a
}

// explain 说明这次为什么续接不上（调用方已确定连接上一次完整结束、这次没续接）。items、marks 是这次的输入和逐条摘要，
// props 是这次的请求字段摘要。
func (s continuation) explain(props [][32]byte, items []any, marks []itemMark) *contMiss {
	h := s.hist
	if h == nil {
		if !s.lost {
			return nil
		}
		return &contMiss{reason: "上一次的输出没有记全", count: len(marks)}
	}
	m := &contMiss{count: len(marks), previousCount: len(h.marks)}
	for i, p := range h.props {
		if i < len(props) && p != props[i] {
			m.reason, m.property = "请求设置变了", "conversation"
			if i > 0 {
				m.property = contProperties[i-1]
			}
			return m
		}
	}
	for i := range min(len(marks), len(h.marks)) {
		prev, cur := h.marks[i], marks[i]
		if prev.digest == cur.digest {
			continue
		}
		m.reason, m.index, m.output, m.previous, m.current = "历史条目不同", i, i >= h.input.count, prev.kind, cur.kind
		if prev.fields != nil && prev.kind == cur.kind {
			m.fields = diffFields(prev.fields, fieldMarks(items[i], true))
		}
		return m
	}
	switch {
	case len(marks) < len(h.marks):
		m.reason, m.index, m.output, m.previous = "客户端的历史比上次短", len(marks), len(marks) >= h.input.count, h.marks[len(marks)].kind
	case len(marks) == len(h.marks):
		m.reason = "没有新增的条目"
	default:
		return nil // 前缀相同又有新增的条目时能续接，不会到这里
	}
	return m
}

// itemKind 是条目的类型（type 字段），不是对象时为 "?"。
func itemKind(v any) string {
	if obj, ok := v.(map[string]any); ok {
		kind, _ := obj["type"].(string)
		return kind
	}
	return "?"
}

// fieldMarks 是条目里参与比较的各字段（不认识的类型是全部字段）的摘要和形状；input 为真时另算宿主记下的工具结果。
func fieldMarks(v any, input bool) []fieldMark {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	kind, _ := obj["type"].(string)
	if kind == "compaction_summary" {
		kind = "compaction"
	}
	names, known := shapeFields(shapeItem, kind, obj)
	if !known {
		names = make([]string, 0, len(obj))
		for k := range obj {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	marks := make([]fieldMark, 0, len(names)+1)
	for _, f := range names {
		h := sha256.New()
		if d := (digester{h}); known {
			d.field(kind, f, obj)
		} else {
			d.raw(obj[f])
		}
		m := fieldMark{name: f, desc: describe(obj[f])}
		h.Sum(m.digest[:0])
		marks = append(marks, m)
	}
	if input && carriesToolResults(obj) {
		h := sha256.New()
		if n := (digester{h}).toolResults(obj); n > 0 {
			m := fieldMark{name: toolResultsField, desc: fmt.Sprintf("工具结果 %d 条", n)}
			h.Sum(m.digest[:0])
			marks = append(marks, m)
		}
	}
	return marks
}

// diffFields 列出两边不同的字段：名字和形状的变化，形状相同时写"内容不同"。
func diffFields(prev, cur []fieldMark) []string {
	byName := make(map[string]fieldMark, len(cur))
	for _, c := range cur {
		byName[c.name] = c
	}
	var out []string
	for _, p := range prev {
		c, ok := byName[p.name]
		delete(byName, p.name)
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s（%s → 无）", p.name, p.desc))
		case c.digest == p.digest:
		case c.desc == p.desc:
			out = append(out, fmt.Sprintf("%s（%s，%s）", p.name, p.desc, sameUntil(p, c, "内容不同")))
		default:
			out = append(out, fmt.Sprintf("%s（%s → %s%s）", p.name, p.desc, c.desc, sameUntil(p, c, "")))
		}
	}
	for _, c := range cur {
		if _, ok := byName[c.name]; ok {
			out = append(out, fmt.Sprintf("%s（无 → %s）", c.name, c.desc))
		}
	}
	if len(out) == 0 {
		out = append(out, "比较的字段都相同")
	}
	return out
}

// sameUntil 说明两个字符串开头相同的部分（"前 N 字节相同"，按 chunkSize 取整）；没有分段摘要、开头一段就不同时
// 返回 none。none 为空时前面带"，"。
func sameUntil(p, c fieldMark, none string) string {
	if p.chunks == nil || c.chunks == nil {
		return none
	}
	n := 0
	for n < min(len(p.chunks), len(c.chunks)) && p.chunks[n] == c.chunks[n] {
		n++
	}
	if n == 0 {
		return none
	}
	s := fmt.Sprintf("前 %d 字节相同", n*chunkSize)
	if none == "" {
		s = "，" + s
	}
	return s
}

// chunkDigests 是字符串按 chunkSize 分段的摘要。
func chunkDigests(s string) []uint64 {
	out := make([]uint64, 0, (len(s)+chunkSize-1)/chunkSize)
	for i := 0; i < len(s); i += chunkSize {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s[i:min(i+chunkSize, len(s))]))
		out = append(out, h.Sum64())
	}
	return out
}

// otherFields 是请求里不决定续接的顶层字段（如 instructions、client_metadata）的摘要和形状，按名字排序。对象按键拆开
// （名字写成"字段.键"）；不比较输入、续接相关的字段（input、previous_response_id，预热的 generate）、决定续接的字段
// （contProperties，变了时续接不上，由 explain 说明）和每次都不同的发出时间（client_metadata 的 wsStartKey）。
// 只用来诊断：上游按前文删推理时，看连接上前后两次请求除了新增的条目还有什么不同。
func otherFields(body map[string]any) []fieldMark {
	marks := make([]fieldMark, 0, len(body))
	add := func(name string, v any) {
		h := sha256.New()
		digester{h}.raw(v)
		m := fieldMark{name: name, desc: describe(v)}
		h.Sum(m.digest[:0])
		if s, ok := v.(string); ok {
			m.chunks = chunkDigests(s)
		}
		marks = append(marks, m)
	}
	for k, v := range body {
		if k == "input" || k == "previous_response_id" || k == "generate" || slices.Contains(contProperties, k) {
			continue
		}
		obj, ok := v.(map[string]any)
		if !ok || len(obj) == 0 {
			add(k, v)
			continue
		}
		for sub, sv := range obj {
			if k == "client_metadata" && sub == wsStartKey {
				continue
			}
			add(k+"."+sub, sv)
		}
	}
	slices.SortFunc(marks, func(a, b fieldMark) int { return strings.Compare(a.name, b.name) })
	return marks
}

// drift 列出这次请求（others，见 otherFields）和连接上一次请求相比变了的其他顶层字段；连接上还没有过请求、或都没变时为空。
func (s continuation) drift(others []fieldMark) []string {
	if s.others == nil || slices.EqualFunc(s.others, others, func(a, b fieldMark) bool {
		return a.name == b.name && a.digest == b.digest
	}) {
		return nil
	}
	return diffFields(s.others, others)
}

// describe 是一个 JSON 值的形状：字符串的长度、列表的条数和元素类型、对象的键名，不含内容。
func describe(v any) string {
	switch x := v.(type) {
	case nil:
		return "无"
	case string:
		return fmt.Sprintf("字符串 %d 字节", len(x))
	case bool:
		return "布尔值"
	case json.Number, float64:
		return "数字"
	case []any:
		var kinds []string
		for _, it := range x {
			if k := itemKind(it); k != "" && k != "?" && !slices.Contains(kinds, k) {
				kinds = append(kinds, k)
			}
		}
		s := fmt.Sprintf("列表 %d 项", len(x))
		if len(kinds) > 0 {
			s += "（" + strings.Join(kinds, "、") + "）"
		}
		return s
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 12 {
			keys = append(keys[:12], "…")
		}
		return "对象（" + strings.Join(keys, "、") + "）"
	}
	return "其他"
}
