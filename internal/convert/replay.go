package convert

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"sort"
	"strings"
	"unicode"

	"github.com/tidwall/gjson"
)

// 补回推理：Chat Completions、Anthropic Messages 的客户端回传的助手消息只有正文和工具调用（Anthropic 另有思考块），
// 没有上游输出时的推理、条目 ID 这些。网关记下每次回复的上游原始输出，客户端下一轮带回这条回复时换回原始输出：上游接着
// 之前的推理，历史也和上游记的一样、能增量续接。
//
// 上游只在推理之前的对话和生成时一字不差时才用这段推理（前文改过的会删掉，线上实测），所以按"生成时的完整输入 + 回复的
// 可见内容"认回复：从对话开头逐轮往后，前文（含已换回的）的摘要和这条回复的正文、工具调用都对上才换。前文变了就不换，
// 换了也会被上游删掉。

// Digest 是对话条目的摘要。
type Digest [32]byte

// push 把一个条目（原始 JSON）接到摘要后面。
func (d Digest) push(raw []byte) Digest {
	h := sha256.New()
	h.Write(d[:])
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(raw)))
	h.Write(n[:])
	h.Write(raw)
	var out Digest
	h.Sum(out[:0])
	return out
}

// Replay 在 body（Responses 请求体）的 input 里找出助手的回复（连着的助手消息、工具调用和推理条目），按前文的摘要和回复
// 的可见内容向 lookup 要上游的原始输出，要到的换掉。返回换过的请求体（没换时是 body 本身）、整个 input（换过之后）的摘要
// （记这次回复时用，见 ReplayEntry）和换了几条回复。input 不是数组时 ok 为 false，不用记这次的回复。
func Replay(body []byte, lookup func(key Digest) []json.RawMessage) (out []byte, end Digest, replayed int, ok bool) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() || input.Index <= 0 || !bytes.Equal(body[input.Index:input.Index+len(input.Raw)], []byte(input.Raw)) {
		return body, Digest{}, 0, false
	}
	items := input.Array()
	raws := make([][]byte, 0, len(items))
	for i := 0; i < len(items); {
		if !replyItem(items[i]) {
			raws = append(raws, []byte(items[i].Raw))
			end = end.push(raws[len(raws)-1])
			i++
			continue
		}
		j := i
		for j < len(items) && replyItem(items[j]) {
			j++
		}
		run := make([][]byte, 0, j-i)
		for _, it := range items[i:j] {
			run = append(run, []byte(it.Raw))
		}
		if key, ok := replyKey(end, items[i:j]); ok {
			if orig := lookup(key); len(orig) > 0 {
				run = run[:0]
				for _, it := range orig {
					run = append(run, it)
				}
				replayed++
			}
		}
		for _, raw := range run {
			raws = append(raws, raw)
			end = end.push(raw)
		}
		i = j
	}
	if replayed == 0 {
		return body, end, 0, true
	}
	var b bytes.Buffer
	b.Grow(len(body))
	b.Write(body[:input.Index])
	b.WriteByte('[')
	b.Write(bytes.Join(raws, []byte{','}))
	b.WriteByte(']')
	b.Write(body[input.Index+len(input.Raw):])
	return b.Bytes(), end, replayed, true
}

// ReplayEntry 是记下一次回复要用的键和条目：prefix 是这次请求的 input 的摘要（Replay 返回的 end），output 是上游的原始
// 输出。没带加密内容的推理条目去掉（无状态请求里上游认不了）。没有可见内容（正文、工具调用）时 ok 为 false，不用记。
func ReplayEntry(prefix Digest, output []json.RawMessage) (key Digest, items []json.RawMessage, ok bool) {
	results := make([]gjson.Result, 0, len(output))
	for _, raw := range output {
		it := gjson.ParseBytes(raw)
		if it.Get("type").String() == "reasoning" && strings.TrimSpace(it.Get("encrypted_content").String()) == "" {
			continue
		}
		results = append(results, it)
		items = append(items, raw)
	}
	key, ok = replyKey(prefix, results)
	return key, items, ok
}

// replyItem 报告条目是不是助手回复的一部分：助手消息、工具调用、推理。
func replyItem(it gjson.Result) bool {
	switch it.Get("type").String() {
	case "message":
		return it.Get("role").String() == "assistant"
	case "function_call", "custom_tool_call", "reasoning":
		return true
	}
	return false
}

// replyKey 是一条回复的键：前文的摘要加回复的可见内容。可见内容是客户端拿到、下一轮会带回的部分：正文和拒绝（按顺序
// 拼起来，去掉空白，客户端常把首尾空白去掉）、工具调用（调用 ID、工具名、参数，参数按 JSON 比较、不论键的顺序和空白）；
// 推理、联网搜索这类客户端带不回的条目不算。没有可见内容时 ok 为 false。
func replyKey(prefix Digest, items []gjson.Result) (Digest, bool) {
	var text strings.Builder
	var calls [][]byte
	for _, it := range items {
		switch it.Get("type").String() {
		case "message":
			for _, p := range it.Get("content").Array() {
				switch p.Get("type").String() {
				case "output_text":
					text.WriteString(p.Get("text").String())
				case "refusal":
					text.WriteString(p.Get("refusal").String())
				}
			}
		case "function_call":
			calls = append(calls, call("function", it.Get("call_id").String(), it.Get("name").String(),
				canonicalJSON(it.Get("arguments").String())))
		case "custom_tool_call":
			calls = append(calls, call("custom", it.Get("call_id").String(), it.Get("name").String(), it.Get("input").String()))
		}
	}
	visible := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text.String())
	if visible == "" && len(calls) == 0 {
		return Digest{}, false
	}
	key := prefix.push([]byte("reply")).push([]byte(visible))
	for _, c := range calls {
		key = key.push(c)
	}
	return key, true
}

// call 把一次工具调用的各项编成一段（各项带长度，互不混淆）。
func call(fields ...string) []byte {
	var b bytes.Buffer
	for _, f := range fields {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		b.Write(n[:])
		b.WriteString(f)
	}
	return b.Bytes()
}

// canonicalJSON 把 JSON 文本编成不论键的顺序和空白的形式，数字保留原文；不是 JSON 时去掉首尾空白原样用。
func canonicalJSON(s string) string {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	writeCanonical(&b, v)
	return b.String()
}

func writeCanonical(b *strings.Builder, v any) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, k)
			b.WriteByte(':')
			writeCanonical(b, x[k])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, it := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, it)
		}
		b.WriteByte(']')
	default:
		b.Write(Marshal(x))
	}
}

// Output 收集流式事件里上游输出的条目（原始 JSON），读到 response.completed 时完成。response.completed 里的 output
// 为空时用逐条的 response.output_item.done（按 output_index 排）。
type Output struct {
	items map[int64][]byte
	final []json.RawMessage
	done  bool
}

// Event 处理一个流式事件（SSE data 的内容）。
func (o *Output) Event(data []byte) {
	switch gjson.GetBytes(data, "type").String() {
	case "response.output_item.done":
		if o.items == nil {
			o.items = map[int64][]byte{}
		}
		if it := gjson.GetBytes(data, "item"); it.IsObject() {
			o.items[gjson.GetBytes(data, "output_index").Int()] = []byte(it.Raw)
		}
	case "response.completed":
		o.done = true
		o.final, _ = OutputOf(gjson.GetBytes(data, "response").Raw)
	}
}

// Items 返回上游完整输出的条目，没读到 response.completed 时 ok 为 false。
func (o *Output) Items() (items []json.RawMessage, ok bool) {
	if !o.done {
		return nil, false
	}
	if len(o.final) > 0 {
		return o.final, true
	}
	idx := make([]int64, 0, len(o.items))
	for i := range o.items {
		idx = append(idx, i)
	}
	sort.Slice(idx, func(a, b int) bool { return idx[a] < idx[b] })
	for _, i := range idx {
		items = append(items, o.items[i])
	}
	return items, true
}

// OutputOf 取 Responses 响应对象（执行层非流式返回的）的输出条目（原始 JSON）；响应没完成（status 不是 completed）时
// ok 为 false。
func OutputOf(resp string) (items []json.RawMessage, ok bool) {
	r := gjson.Parse(resp)
	if r.Get("status").String() != "completed" {
		return nil, false
	}
	for _, it := range r.Get("output").Array() {
		if it.IsObject() {
			items = append(items, json.RawMessage(it.Raw))
		}
	}
	return items, true
}
