// Package videoread 把 OpenAI Responses 的视频读取（video_read 工具，execution 为 client：调用方自己读视频，交回画面和
// 音频）转成上游认的函数调用，再把结果转回规范的样子。上游没有这个工具，网关用两个函数工具模拟：
//
//   - 工具 {"type":"video_read","execution":"client"} 换成函数工具 video_metadata、video_read（严格模式，参数对应规范的
//     读取请求；模型收不了音频时只能要画面）。
//   - 用户消息里的 input_video_reference 换成一段说明文字（带 video_id，模型调用工具时传它）。
//   - 回放的 video_metadata_call、video_read_call 换成 function_call，参数按固定顺序重写（补回推理按 JSON 比较参数，
//     能换回上游的原样）；video_metadata_call_output、video_read_call_output 换成 function_call_output，画面和音频
//     照官方视频应用交给模型的样子排（"Frame at N seconds." 加 input_image，"Audio from N seconds." 加 input_audio）。
//   - 响应里这两个函数的调用换成 video_metadata_call、video_read_call，参数的增量事件不发，响应对象里的 tools 换回
//     客户端原来的（见 Projector）。
//
// 转换不记状态：HTTP 客户端每次发完整的历史，WebSocket 入站拼回完整对话后再转。规范见 OpenAI 的视频理解指南
// （tools-video-understanding）和官方 SDK 的类型。
package videoread

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
)

// 给模型的两个函数工具的名字。
const (
	MetadataFunction = "video_metadata"
	ReadFunction     = "video_read"
)

// videoIDLimit 是 video_id 的长度上限（规范：1 到 64 个 UTF-8 字节）。
const videoIDLimit = 64

// Error 是请求不合规范，回 400。
type Error struct {
	Param   string // 出错的位置，如 input[2].output.frames[0].image_url
	Message string
}

func (e *Error) Error() string {
	if e.Param == "" {
		return "video_read: " + e.Message
	}
	return "video_read: " + e.Param + ": " + e.Message
}

func errorf(param, format string, args ...any) *Error {
	return &Error{Param: param, Message: fmt.Sprintf(format, args...)}
}

// Client 报告请求要不要走这里：tools（请求体顶层的 tools）里有 execution 为 client 的 video_read 工具。
func Client(tools gjson.Result) bool {
	found := false
	tools.ForEach(func(_, t gjson.Result) bool {
		found = t.Get("type").String() == "video_read" && t.Get("execution").String() == "client"
		return !found
	})
	return found
}

// Options 是转换的选项。
type Options struct {
	// Audio 为 true 时模型能收音频：给模型的读取工具才能要音频，交回的音频才交给模型（否则换成一句说明）。
	Audio bool
}

// Convert 把请求体（Responses，见 Client）转成上游认的：工具、视频引用、回放的读取调用和结果换掉，其他内容原样不动。
// 返回转好的请求体和把结果转回去的 Projector。请求不合规范时返回 *Error。
func Convert(body []byte, opts Options) ([]byte, *Projector, error) {
	tools := gjson.GetBytes(body, "tools")
	newTools, err := convertTools(tools, opts)
	if err != nil {
		return nil, nil, err
	}
	out, ok := setRaw(body, "tools", newTools)
	if !ok {
		return nil, nil, errorf("tools", "cannot rewrite the tools")
	}
	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		items, changed, err := convertInput(input, opts)
		if err != nil {
			return nil, nil, err
		}
		if changed {
			if out, ok = setRaw(out, "input", items); !ok {
				return nil, nil, errorf("input", "cannot rewrite the input")
			}
		}
	}
	return out, &Projector{tools: json.RawMessage(tools.Raw)}, nil
}

// convertTools 把 video_read 工具换成两个函数工具（放在原来的位置），其他工具原样保留。只能有一个 video_read，客户端
// 自己的函数不能和这两个同名。
func convertTools(tools gjson.Result, opts Options) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('[')
	n, video := 0, 0
	var err error
	tools.ForEach(func(k, t gjson.Result) bool {
		param := fmt.Sprintf("tools[%d]", k.Int())
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		switch t.Get("type").String() {
		case "video_read":
			if video++; video > 1 {
				err = errorf(param, "supply the video_read tool once")
				return false
			}
			if t.Get("execution").String() != "client" {
				err = errorf(param+".execution", "must be \"client\"")
				return false
			}
			b.Write(functionTools(opts.Audio))
			return true
		case "function":
			if name := t.Get("name").String(); name == MetadataFunction || name == ReadFunction {
				err = errorf(param+".name", "the function name %q is reserved for video_read", name)
				return false
			}
		}
		b.WriteString(t.Raw)
		return true
	})
	if err != nil {
		return nil, err
	}
	b.WriteByte(']')
	return b.Bytes(), nil
}

// 给模型的函数工具（严格模式：参数都必填，可选的允许 null）。描述写给模型看。
const (
	metadataTool = `{"type":"function","name":"video_metadata","strict":true,` +
		`"description":"Get the duration, frame size, frame rate and audio presence of an attached video. Call it before reading a video you have not inspected.",` +
		`"parameters":{"type":"object","properties":{"video_id":{"type":"string","description":"The video_id of an attached video."}},` +
		`"required":["video_id"],"additionalProperties":false}}`
	readToolHead = `{"type":"function","name":"video_read","strict":true,` +
		`"description":"Read the interval [start_seconds, end_seconds) of an attached video and get timestamped frames%s. Sample sparingly (a low fps, a small size) and read more intervals only when needed: dense or long reads are slow and costly.",` +
		`"parameters":{"type":"object","properties":{` +
		`"video_id":{"type":"string","description":"The video_id of an attached video."},` +
		`"start_seconds":{"type":"number","description":"Start of the interval in source seconds, inclusive."},` +
		`"end_seconds":{"type":"number","description":"End of the interval in source seconds, exclusive."},` +
		`"modalities":{"type":"array","items":{"type":"string","enum":%s},"description":"%s"},` +
		`"fps":{"type":["number","null"],"description":"Frames per second to sample, 0.01 to 60; null when frames are not requested (defaults to 1)."},` +
		`"width":{"type":["integer","null"],"description":"Output frame width in pixels, or null for the default."},` +
		`"height":{"type":["integer","null"],"description":"Output frame height in pixels, or null for the default."},` +
		`"crop":{"anyOf":[{"type":"null"},{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"},"width":{"type":"integer"},"height":{"type":"integer"}},"required":["x","y","width","height"],"additionalProperties":false}],` +
		`"description":"A rectangle in source pixels from the top-left corner, applied before resizing; null for the full frame."}},` +
		`"required":["video_id","start_seconds","end_seconds","modalities","fps","width","height","crop"],"additionalProperties":false}}`
)

var (
	toolsWithAudio = []byte(metadataTool + "," + fmt.Sprintf(readToolHead, " and audio",
		`["frames","audio"]`, "What to return: frames, audio or both."))
	toolsFramesOnly = []byte(metadataTool + "," + fmt.Sprintf(readToolHead, "",
		`["frames"]`, "What to return. Only frames are available: this model cannot hear audio."))
)

func functionTools(audio bool) []byte {
	if audio {
		return toolsWithAudio
	}
	return toolsFramesOnly
}

// convertInput 换掉 input 里的视频引用、读取调用和结果，其他条目原样（字节不变）。changed 为 false 时没有要换的。
func convertInput(input gjson.Result, opts Options) (out []byte, changed bool, err error) {
	var b bytes.Buffer
	b.Grow(len(input.Raw))
	b.WriteByte('[')
	n := 0
	input.ForEach(func(k, it gjson.Result) bool {
		param := fmt.Sprintf("input[%d]", k.Int())
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		var conv []byte
		switch typ := it.Get("type").String(); typ {
		case "video_metadata_call", "video_read_call":
			conv, err = convertCall(it, typ, param)
		case "video_metadata_call_output":
			conv, err = convertMetadataOutput(it, param)
		case "video_read_call_output":
			conv, err = convertReadOutput(it, param, opts)
		case "message", "":
			conv, err = convertMessage(it, param)
		}
		if err != nil {
			return false
		}
		if conv == nil {
			b.WriteString(it.Raw)
			return true
		}
		changed = true
		b.Write(conv)
		return true
	})
	if err != nil {
		return nil, false, err
	}
	b.WriteByte(']')
	return b.Bytes(), changed, nil
}

// convertMessage 把用户消息里的 input_video_reference 换成说明文字；没有时返回 nil。
func convertMessage(it gjson.Result, param string) ([]byte, error) {
	content := it.Get("content")
	if !content.IsArray() || !strings.Contains(content.Raw, "input_video_reference") {
		return nil, nil
	}
	var b bytes.Buffer
	b.WriteByte('[')
	n, refs := 0, 0
	var err error
	content.ForEach(func(k, p gjson.Result) bool {
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		if p.Get("type").String() != "input_video_reference" {
			b.WriteString(p.Raw)
			return true
		}
		pp := fmt.Sprintf("%s.content[%d]", param, k.Int())
		if role := it.Get("role").String(); role != "user" {
			err = errorf(pp, "video references belong in user messages, not %q", role)
			return false
		}
		if ex := p.Get("execution").String(); ex != "client" {
			err = errorf(pp+".execution", "must be \"client\" like the video_read tool, got %q", ex)
			return false
		}
		var id string
		if id, err = videoID(p.Get("video_id"), pp+".video_id"); err != nil {
			return false
		}
		refs++
		text := fmt.Sprintf("[Attached video, video_id %s. Inspect it with the %s and %s tools before answering about it.]",
			convert.Marshal(id), MetadataFunction, ReadFunction)
		b.WriteString(`{"type":"input_text","text":`)
		b.Write(convert.Marshal(text))
		b.WriteByte('}')
		return true
	})
	if err != nil || refs == 0 {
		return nil, err
	}
	b.WriteByte(']')
	out, ok := setRaw([]byte(it.Raw), "content", b.Bytes())
	if !ok {
		return nil, errorf(param, "cannot rewrite the message")
	}
	return out, nil
}

// videoID 取 video_id：非空字符串，最长 videoIDLimit 字节。
func videoID(v gjson.Result, param string) (string, error) {
	if v.Type != gjson.String || v.String() == "" || len(v.String()) > videoIDLimit {
		return "", errorf(param, "must be a string of 1 to %d bytes", videoIDLimit)
	}
	return v.String(), nil
}

// callID 取 call_id：非空字符串。
func callID(it gjson.Result, param string) ([]byte, error) {
	v := it.Get("call_id")
	if v.Type != gjson.String || strings.TrimSpace(v.String()) == "" {
		return nil, errorf(param+".call_id", "required")
	}
	return []byte(v.Raw), nil
}

// checkExecution 核对条目的 execution：没写或是 client。
func checkExecution(it gjson.Result, param string) error {
	if ex := it.Get("execution"); ex.Exists() && ex.String() != "client" {
		return errorf(param+".execution", "must be \"client\" like the video_read tool, got %q", ex.String())
	}
	return nil
}

// convertCall 把回放的读取调用换成 function_call：参数按给模型的函数的参数顺序重写，规范里放在 frames 下的帧率、尺寸、
// 裁剪摊平（没有时为 null）。条目 ID 不带（上游不需要；补回推理能换回原样时会带上）。
func convertCall(it gjson.Result, typ, param string) ([]byte, error) {
	id, err := callID(it, param)
	if err != nil {
		return nil, err
	}
	if err := checkExecution(it, param); err != nil {
		return nil, err
	}
	if _, err := videoID(it.Get("video_id"), param+".video_id"); err != nil {
		return nil, err
	}
	var args object
	args.raw("video_id", []byte(it.Get("video_id").Raw))
	name := MetadataFunction
	if typ == "video_read_call" {
		name = ReadFunction
		for _, f := range []string{"start_seconds", "end_seconds"} {
			if it.Get(f).Type != gjson.Number {
				return nil, errorf(param+"."+f, "must be a number")
			}
			args.raw(f, compact(it.Get(f)))
		}
		modes := it.Get("modalities")
		valid := modes.IsArray() && len(modes.Array()) > 0
		for _, m := range modes.Array() {
			valid = valid && (m.String() == "frames" || m.String() == "audio")
		}
		if !valid {
			return nil, errorf(param+".modalities", "must list \"frames\", \"audio\" or both")
		}
		args.raw("modalities", compact(modes))
		frames := it.Get("frames")
		args.raw("fps", orNull(frames.Get("fps")))
		args.raw("width", orNull(frames.Get("size.width")))
		args.raw("height", orNull(frames.Get("size.height")))
		args.raw("crop", orNull(frames.Get("crop")))
	}
	var call object
	call.str("type", "function_call")
	call.raw("call_id", id)
	call.str("name", name)
	call.str("arguments", string(args.bytes()))
	return call.bytes(), nil
}

// convertMetadataOutput 把元数据结果换成 function_call_output：对象写成 JSON 文字，调用方给的说明文字原样。
func convertMetadataOutput(it gjson.Result, param string) ([]byte, error) {
	id, err := callID(it, param)
	if err != nil {
		return nil, err
	}
	if err := checkExecution(it, param); err != nil {
		return nil, err
	}
	output := it.Get("output")
	var text string
	switch {
	case output.Type == gjson.String:
		text = output.String()
	case output.IsObject():
		text = string(compact(output))
	default:
		return nil, errorf(param+".output", "must be the video metadata or a diagnostic string")
	}
	return functionOutput(id, convert.Marshal(text)), nil
}

// convertReadOutput 把读取结果换成 function_call_output：内容是逐帧的时间说明加画面、音频的起点说明加音频（照官方视频
// 应用交给模型的样子）；调用方给的说明文字原样。模型收不了音频时音频换成一句说明。
func convertReadOutput(it gjson.Result, param string, opts Options) ([]byte, error) {
	id, err := callID(it, param)
	if err != nil {
		return nil, err
	}
	if err := checkExecution(it, param); err != nil {
		return nil, err
	}
	output := it.Get("output")
	if output.Type == gjson.String {
		return functionOutput(id, []byte(output.Raw)), nil
	}
	if !output.IsObject() {
		return nil, errorf(param+".output", "must be the frames and audio or a diagnostic string")
	}
	var b bytes.Buffer
	b.WriteByte('[')
	parts := 0
	part := func(typ, key string, value []byte) {
		if parts > 0 {
			b.WriteByte(',')
		}
		parts++
		b.WriteString(`{"type":"` + typ + `","` + key + `":`)
		b.Write(value)
		b.WriteByte('}')
	}
	frames := output.Get("frames")
	if frames.Exists() && !frames.IsArray() {
		return nil, errorf(param+".output.frames", "must be an array")
	}
	for i, f := range frames.Array() {
		fp := fmt.Sprintf("%s.output.frames[%d]", param, i)
		ts, url := f.Get("timestamp_seconds"), f.Get("image_url")
		if ts.Type != gjson.Number {
			return nil, errorf(fp+".timestamp_seconds", "must be a number")
		}
		if url.Type != gjson.String || !(strings.HasPrefix(url.String(), "data:image/jpeg;base64,") ||
			strings.HasPrefix(url.String(), "data:image/png;base64,")) {
			return nil, errorf(fp+".image_url", "must be an inline JPEG or PNG data URL")
		}
		part("input_text", "text", convert.Marshal("Frame at "+string(compact(ts))+" seconds."))
		part("input_image", "image_url", []byte(url.Raw))
	}
	if audio := output.Get("audio"); audio.Exists() && audio.Type != gjson.Null {
		ap := param + ".output.audio"
		start, url := audio.Get("start_seconds"), audio.Get("audio_url")
		if start.Type != gjson.Number {
			return nil, errorf(ap+".start_seconds", "must be a number")
		}
		if url.Type != gjson.String || !strings.HasPrefix(url.String(), "data:audio/") {
			return nil, errorf(ap+".audio_url", "must be an inline audio data URL")
		}
		if opts.Audio {
			part("input_text", "text", convert.Marshal("Audio from "+string(compact(start))+" seconds."))
			part("input_audio", "audio_url", []byte(url.Raw))
		} else {
			part("input_text", "text", convert.Marshal("Audio omitted: this model cannot hear audio."))
		}
	}
	if parts == 0 {
		part("input_text", "text", convert.Marshal("No frames or audio were returned for this read."))
	}
	b.WriteByte(']')
	return functionOutput(id, b.Bytes()), nil
}

// functionOutput 是一个 function_call_output 条目，id 是 call_id 的 JSON，output 是结果的 JSON（文字或内容数组）。
func functionOutput(id, output []byte) []byte {
	var o object
	o.str("type", "function_call_output")
	o.raw("call_id", id)
	o.raw("output", output)
	return o.bytes()
}

// compact 是值的紧凑 JSON（数字保留原文）。
func compact(v gjson.Result) []byte {
	var b bytes.Buffer
	if json.Compact(&b, []byte(v.Raw)) != nil {
		return []byte(v.Raw)
	}
	return b.Bytes()
}

// orNull 是值的紧凑 JSON，没有时为 null。
func orNull(v gjson.Result) []byte {
	if !v.Exists() {
		return []byte("null")
	}
	return compact(v)
}

// object 按写入顺序拼一个 JSON 对象。
type object struct {
	b bytes.Buffer
	n int
}

func (o *object) raw(key string, value []byte) {
	if o.n == 0 {
		o.b.WriteByte('{')
	} else {
		o.b.WriteByte(',')
	}
	o.n++
	o.b.Write(convert.Marshal(key))
	o.b.WriteByte(':')
	o.b.Write(value)
}

func (o *object) str(key, value string) {
	o.raw(key, convert.Marshal(value))
}

func (o *object) bytes() []byte {
	if o.n == 0 {
		return []byte("{}")
	}
	return append(o.b.Bytes(), '}')
}
