package videoread

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// Projector 把上游的结果转回规范的样子：两个函数的调用换成 video_metadata_call、video_read_call（条目 ID 的 fc_ 换成
// vmc_、vrc_），它们参数的增量事件不发，响应对象里的 tools 换回客户端原来的。流式时一个请求一个，不能并发用。
type Projector struct {
	tools json.RawMessage // 客户端原来的 tools
	// calls 是流式时已开始的视频调用：output_index → 是不是读取（否则是元数据）。
	calls map[int64]bool
	// seq 是下一个事件的序号：删掉参数事件后序号重排，保持连续；next 为 false 时还没见到第一个带序号的事件。
	seq  int64
	next bool
	// invalid 表示模型的视频调用参数不对（严格模式下不该出现），客户端执行不了：响应改成失败。
	invalid bool
}

// Event 转一个流式事件（SSE data 的内容），返回要发给客户端的 data；返回 nil 时这个事件不发。
func (p *Projector) Event(data []byte) []byte {
	typ := gjson.GetBytes(data, "type").String()
	switch typ {
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(data, "item")
		if read, ok := videoCall(item); ok {
			index := gjson.GetBytes(data, "output_index").Int()
			if p.calls == nil {
				p.calls = map[int64]bool{}
			}
			p.calls[index] = read
			call, ok := p.call(item, read, typ == "response.output_item.done")
			if !ok {
				p.invalid = true
				return nil
			}
			data = set(data, "item", call)
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		if _, ok := p.calls[gjson.GetBytes(data, "output_index").Int()]; ok {
			return nil
		}
	default:
		if gjson.GetBytes(data, "response").IsObject() {
			data = p.response(data, "response.", typ == "response.completed")
		}
	}
	return p.number(data)
}

// Response 转非流式的响应对象。
func (p *Projector) Response(raw []byte) []byte {
	return p.response(raw, "", gjson.GetBytes(raw, "status").String() == "completed")
}

// response 转响应对象（在 data 的 path 下，path 为空或以点结尾）：tools 换回客户端的，输出里的视频调用换掉。completed
// 为 true 时是正常完成的响应：模型的视频调用不对时改成失败。
func (p *Projector) response(data []byte, path string, completed bool) []byte {
	if gjson.GetBytes(data, path+"tools").Exists() && len(p.tools) > 0 {
		data = set(data, path+"tools", p.tools)
	}
	for i, item := range gjson.GetBytes(data, path+"output").Array() {
		read, ok := videoCall(item)
		if !ok {
			continue
		}
		call, ok := p.call(item, read, true)
		if !ok {
			p.invalid = true
			continue
		}
		data = set(data, path+"output."+strconv.Itoa(i), call)
	}
	if completed && p.invalid {
		if path != "" {
			data = setString(data, "type", "response.failed")
		}
		data = setString(data, path+"status", "failed")
		data = set(data, path+"error", []byte(`{"code":"server_error","message":"the model made an invalid video_read call"}`))
	}
	return data
}

// number 给带序号的事件重排序号（从上游第一个事件的序号起连续）。
func (p *Projector) number(data []byte) []byte {
	seq := gjson.GetBytes(data, "sequence_number")
	if seq.Type != gjson.Number {
		return data
	}
	if !p.next {
		p.seq, p.next = seq.Int(), true
	}
	if seq.Int() != p.seq {
		data = setInt(data, "sequence_number", p.seq)
	}
	p.seq++
	return data
}

// videoCall 报告条目是不是给模型的两个函数之一的调用，read 为 true 时是读取。
func videoCall(item gjson.Result) (read, ok bool) {
	if item.Get("type").String() != "function_call" {
		return false, false
	}
	switch item.Get("name").String() {
	case MetadataFunction:
		return false, true
	case ReadFunction:
		return true, true
	}
	return false, false
}

// call 把函数调用条目换成规范的视频调用。done 为 false 时调用刚开始、参数还没有，只给 ID 和状态。参数不对时 ok 为
// false。
func (p *Projector) call(item gjson.Result, read, done bool) ([]byte, bool) {
	var o object
	prefix := "vmc_"
	if read {
		prefix = "vrc_"
		o.str("type", "video_read_call")
	} else {
		o.str("type", "video_metadata_call")
	}
	id := item.Get("id").String()
	o.str("id", prefix+strings.TrimPrefix(id, "fc_"))
	o.raw("call_id", orNull(item.Get("call_id")))
	o.str("execution", "client")
	status := item.Get("status").String()
	if status == "" {
		status = "completed"
	}
	if !done {
		status = "in_progress"
	}
	if read {
		o.str("status", status)
	}
	if !done {
		return o.bytes(), true
	}
	// 没正常完成的调用（输出被截断等）参数可能不全，有多少给多少；正常完成的参数不对时 ok 为 false。
	partial := func() ([]byte, bool) {
		if status == "completed" {
			return nil, false
		}
		return o.bytes(), true
	}
	args := gjson.Parse(item.Get("arguments").String())
	video := args.Get("video_id")
	if !args.IsObject() || video.Type != gjson.String || video.String() == "" {
		return partial()
	}
	o.raw("video_id", []byte(video.Raw))
	if !read {
		return o.bytes(), true
	}
	start, end, modes := args.Get("start_seconds"), args.Get("end_seconds"), args.Get("modalities")
	if start.Type != gjson.Number || end.Type != gjson.Number || !modes.IsArray() {
		return partial()
	}
	o.raw("start_seconds", compact(start))
	o.raw("end_seconds", compact(end))
	o.raw("modalities", compact(modes))
	if strings.Contains(modes.Raw, `"frames"`) {
		var frames object
		if fps := args.Get("fps"); fps.Type == gjson.Number {
			frames.raw("fps", compact(fps))
		} else {
			frames.raw("fps", []byte("1"))
		}
		if w, h := args.Get("width"), args.Get("height"); w.Type == gjson.Number && h.Type == gjson.Number {
			var size object
			size.raw("width", compact(w))
			size.raw("height", compact(h))
			frames.raw("size", size.bytes())
		}
		if crop := args.Get("crop"); crop.IsObject() {
			frames.raw("crop", compact(crop))
		}
		o.raw("frames", frames.bytes())
	}
	return o.bytes(), true
}

// eventBytes 是一个 SSE 事件：event 行是事件类型，data 是单行 JSON。
func eventBytes(data []byte) []byte {
	var b bytes.Buffer
	if typ := gjson.GetBytes(data, "type").String(); typ != "" && !strings.ContainsAny(typ, "\r\n") {
		b.WriteString("event: " + typ + "\n")
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// SSE 转一个流式事件并编码成 SSE（见 Event），这个事件不发时返回 nil。
func (p *Projector) SSE(data []byte) []byte {
	out := p.Event(data)
	if out == nil {
		return nil
	}
	return eventBytes(out)
}
