package videoread

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const (
	png  = "data:image/png;base64,iVBORw0KGgo="
	jpeg = "data:image/jpeg;base64,/9j/4AAQ"
	wav  = "data:audio/wav;base64,UklGRg=="
)

func convertOK(t *testing.T, body string, opts Options) ([]byte, *Projector) {
	t.Helper()
	if !Client(gjson.Get(body, "tools")) {
		t.Fatalf("Client = false for %s", body)
	}
	out, p, err := Convert([]byte(body), opts)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if !gjson.ValidBytes(out) {
		t.Fatalf("invalid JSON: %s", out)
	}
	return out, p
}

func TestClient(t *testing.T) {
	for body, want := range map[string]bool{
		`{"tools":[{"type":"function","name":"f"},{"type":"video_read","execution":"client"}]}`: true,
		`{"tools":[{"type":"video_read","execution":"server"}]}`:                                false,
		`{"tools":[{"type":"function","name":"video_read"}]}`:                                   false,
		`{"input":"hi"}`: false,
	} {
		if got := Client(gjson.Get(body, "tools")); got != want {
			t.Errorf("Client(%s) = %v", body, got)
		}
	}
}

// 工具换成两个函数（原位置），其他工具和请求的其他部分一个字节不变；模型收不了音频时读取只能要画面。
func TestConvertTools(t *testing.T) {
	body := `{"model":"m","tools":[{"type":"function","name":"f","parameters":{}},{"type":"video_read","execution":"client"},{"type":"web_search"}],"input":"hi","stream":true}`
	out, p := convertOK(t, body, Options{Audio: true})
	tools := gjson.GetBytes(out, "tools").Array()
	if len(tools) != 4 || tools[0].Raw != `{"type":"function","name":"f","parameters":{}}` || tools[3].Raw != `{"type":"web_search"}` ||
		tools[1].Get("name").String() != MetadataFunction || tools[2].Get("name").String() != ReadFunction ||
		!tools[2].Get("strict").Bool() {
		t.Fatalf("tools = %s", gjson.GetBytes(out, "tools").Raw)
	}
	if got := tools[2].Get("parameters.properties.modalities.items.enum").Raw; got != `["frames","audio"]` {
		t.Fatalf("audio enum = %s", got)
	}
	if !strings.HasPrefix(string(out), `{"model":"m","tools":[`) || !strings.HasSuffix(string(out), `],"input":"hi","stream":true}`) {
		t.Fatalf("other fields changed: %s", out)
	}
	if string(p.tools) != gjson.Get(body, "tools").Raw {
		t.Fatalf("projector tools = %s", p.tools)
	}
	out, _ = convertOK(t, body, Options{})
	if got := gjson.GetBytes(out, "tools.2.parameters.properties.modalities.items.enum").Raw; got != `["frames"]` {
		t.Fatalf("frames-only enum = %s", got)
	}
	for _, tc := range []struct{ body, param string }{
		{`{"tools":[{"type":"video_read","execution":"client"},{"type":"video_read","execution":"client"}]}`, "tools[1]"},
		{`{"tools":[{"type":"video_read","execution":"server"},{"type":"video_read","execution":"client"}]}`, "tools[0].execution"},
		{`{"tools":[{"type":"video_read","execution":"client"},{"type":"function","name":"video_read"}]}`, "tools[1].name"},
	} {
		_, _, err := Convert([]byte(tc.body), Options{})
		var e *Error
		if !errors.As(err, &e) || e.Param != tc.param {
			t.Errorf("Convert(%s) err = %v, want param %s", tc.body, err, tc.param)
		}
	}
}

// 视频引用换成说明文字，消息的其他部分、其他条目字节不变。
func TestConvertReference(t *testing.T) {
	other := `{"type":"message","role":"user","content":[{"type":"input_text","text":"earlier"}]}`
	body := `{"tools":[{"type":"video_read","execution":"client"}],"input":[` + other + `,` +
		`{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"clip \"1\""},{"type":"input_text","text":"What happens?"}]}]}`
	out, _ := convertOK(t, body, Options{})
	items := gjson.GetBytes(out, "input").Array()
	if len(items) != 2 || items[0].Raw != other {
		t.Fatalf("input = %s", gjson.GetBytes(out, "input").Raw)
	}
	parts := items[1].Get("content").Array()
	if len(parts) != 2 || parts[0].Get("type").String() != "input_text" ||
		!strings.Contains(parts[0].Get("text").String(), `video_id "clip \"1\""`) || parts[1].Raw != `{"type":"input_text","text":"What happens?"}` ||
		items[1].Get("role").String() != "user" {
		t.Fatalf("message = %s", items[1].Raw)
	}
	for _, tc := range []struct{ part, role, param string }{
		{`{"type":"input_video_reference","execution":"server","file_id":"file-1"}`, "user", "input[0].content[0].execution"},
		{`{"type":"input_video_reference","execution":"client"}`, "user", "input[0].content[0].video_id"},
		{`{"type":"input_video_reference","execution":"client","video_id":"` + strings.Repeat("x", 65) + `"}`, "user", "input[0].content[0].video_id"},
		{`{"type":"input_video_reference","execution":"client","video_id":"a"}`, "assistant", "input[0].content[0]"},
	} {
		body := `{"tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"` + tc.role + `","content":[` + tc.part + `]}]}`
		_, _, err := Convert([]byte(body), Options{})
		var e *Error
		if !errors.As(err, &e) || e.Param != tc.param {
			t.Errorf("part %s: err = %v, want param %s", tc.part, err, tc.param)
		}
	}
}

// 回放的读取调用和结果换成函数调用和结果。
func TestConvertCallsAndOutputs(t *testing.T) {
	input := `[
		{"type":"video_metadata_call","id":"vmc_1","call_id":"c1","execution":"client","video_id":"a"},
		{"type":"video_metadata_call_output","call_id":"c1","execution":"client","output":{"duration_seconds":6.2,"width":320,"height":240,"source_fps":60,"has_audio":true}},
		{"type":"video_read_call","id":"vrc_2","call_id":"c2","execution":"client","status":"completed","video_id":"a","start_seconds":0,"end_seconds":2.5,
			"modalities":["frames","audio"],"frames":{"fps":2,"size":{"width":160,"height":120},"crop":{"x":0,"y":0,"width":320,"height":240}}},
		{"type":"video_read_call_output","call_id":"c2","execution":"client","status":"completed",
			"output":{"frames":[{"timestamp_seconds":0,"image_url":"` + png + `"},{"timestamp_seconds":0.5,"image_url":"` + jpeg + `"}],"audio":{"start_seconds":0,"audio_url":"` + wav + `"}}},
		{"type":"video_read_call","call_id":"c3","execution":"client","status":"completed","video_id":"a","start_seconds":3,"end_seconds":4,"modalities":["audio"]},
		{"type":"video_read_call_output","call_id":"c3","execution":"client","status":"completed","output":"cannot decode"}]`
	body := `{"tools":[{"type":"video_read","execution":"client"}],"input":` + input + `}`
	out, _ := convertOK(t, body, Options{Audio: true})
	items := gjson.GetBytes(out, "input").Array()
	if len(items) != 6 {
		t.Fatalf("input = %s", gjson.GetBytes(out, "input").Raw)
	}
	want := []string{
		`{"type":"function_call","call_id":"c1","name":"video_metadata","arguments":"{\"video_id\":\"a\"}"}`,
		`{"type":"function_call_output","call_id":"c1","output":"{\"duration_seconds\":6.2,\"width\":320,\"height\":240,\"source_fps\":60,\"has_audio\":true}"}`,
		`{"type":"function_call","call_id":"c2","name":"video_read","arguments":"{\"video_id\":\"a\",\"start_seconds\":0,\"end_seconds\":2.5,\"modalities\":[\"frames\",\"audio\"],\"fps\":2,\"width\":160,\"height\":120,\"crop\":{\"x\":0,\"y\":0,\"width\":320,\"height\":240}}"}`,
		`{"type":"function_call_output","call_id":"c2","output":[` +
			`{"type":"input_text","text":"Frame at 0 seconds."},{"type":"input_image","image_url":"` + png + `"},` +
			`{"type":"input_text","text":"Frame at 0.5 seconds."},{"type":"input_image","image_url":"` + jpeg + `"},` +
			`{"type":"input_text","text":"Audio from 0 seconds."},{"type":"input_audio","audio_url":"` + wav + `"}]}`,
		`{"type":"function_call","call_id":"c3","name":"video_read","arguments":"{\"video_id\":\"a\",\"start_seconds\":3,\"end_seconds\":4,\"modalities\":[\"audio\"],\"fps\":null,\"width\":null,\"height\":null,\"crop\":null}"}`,
		`{"type":"function_call_output","call_id":"c3","output":"cannot decode"}`,
	}
	for i, w := range want {
		if items[i].Raw != w {
			t.Errorf("item %d\n got %s\nwant %s", i, items[i].Raw, w)
		}
	}
	// 模型收不了音频时音频换成说明。
	out, _ = convertOK(t, body, Options{})
	if got := gjson.GetBytes(out, "input.3.output.4").Raw; got != `{"type":"input_text","text":"Audio omitted: this model cannot hear audio."}` ||
		gjson.GetBytes(out, "input.3.output.#").Int() != 5 {
		t.Fatalf("audio without support = %s", gjson.GetBytes(out, "input.3.output").Raw)
	}
	for _, tc := range []struct{ item, param string }{
		{`{"type":"video_read_call","call_id":"c","video_id":"a","start_seconds":"0","end_seconds":1,"modalities":["frames"]}`, "input[0].start_seconds"},
		{`{"type":"video_read_call","call_id":"c","video_id":"a","start_seconds":0,"end_seconds":1,"modalities":["text"]}`, "input[0].modalities"},
		{`{"type":"video_metadata_call","call_id":"c","execution":"server","file_id":"f"}`, "input[0].execution"},
		{`{"type":"video_read_call_output","output":"x"}`, "input[0].call_id"},
		{`{"type":"video_read_call_output","call_id":"c","output":{"frames":[{"timestamp_seconds":0,"image_url":"https://x/y.png"}]}}`, "input[0].output.frames[0].image_url"},
		{`{"type":"video_read_call_output","call_id":"c","output":{"audio":{"start_seconds":0,"audio_url":"data:image/png;base64,x"}}}`, "input[0].output.audio.audio_url"},
		{`{"type":"video_metadata_call_output","call_id":"c","output":3}`, "input[0].output"},
	} {
		body := `{"tools":[{"type":"video_read","execution":"client"}],"input":[` + tc.item + `]}`
		_, _, err := Convert([]byte(body), Options{Audio: true})
		var e *Error
		if !errors.As(err, &e) || e.Param != tc.param {
			t.Errorf("item %s: err = %v, want param %s", tc.item, err, tc.param)
		}
	}
}

// 没有要换的条目时 input 字节不变。
func TestConvertKeepsPlainInput(t *testing.T) {
	input := `[{"type":"message","role":"user","content":"hi"},{"type":"function_call_output","call_id":"x","output":"y"}]`
	body := `{"tools":[{"type":"video_read","execution":"client"}],"input":` + input + `}`
	out, _ := convertOK(t, body, Options{})
	if got := gjson.GetBytes(out, "input").Raw; got != input {
		t.Fatalf("input = %s", got)
	}
}

// 流式事件：视频调用换成规范的条目，它的参数事件不发，序号重排；别的函数调用不动；响应里的 tools 换回客户端的。
func TestProjectorStream(t *testing.T) {
	_, p := convertOK(t, `{"tools":[{"type":"video_read","execution":"client"},{"type":"function","name":"f"}],"input":"hi"}`, Options{})
	args := `{"video_id":"a","start_seconds":0,"end_seconds":2,"modalities":["frames"],"fps":null,"width":160,"height":90,"crop":null}`
	events := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"r1","status":"in_progress","tools":[{"type":"function","name":"video_metadata"}],"output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"video_read","call_id":"c1","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{"}`,
		`{"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"item_id":"fc_1","arguments":` + string(mustJSON(args)) + `}`,
		`{"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","name":"video_read","call_id":"c1","arguments":` + string(mustJSON(args)) + `}}`,
		`{"type":"response.output_item.added","sequence_number":5,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","name":"f","call_id":"c2","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":6,"output_index":1,"item_id":"fc_2","delta":"{}"}`,
		`{"type":"response.completed","sequence_number":7,"response":{"id":"r1","status":"completed","tools":[],"output":[` +
			`{"id":"fc_1","type":"function_call","status":"completed","name":"video_read","call_id":"c1","arguments":` + string(mustJSON(args)) + `},` +
			`{"id":"fc_2","type":"function_call","status":"completed","name":"f","call_id":"c2","arguments":"{}"}]}}`,
	}
	var got []string
	for _, e := range events {
		if out := p.Event([]byte(e)); out != nil {
			got = append(got, string(out))
		}
	}
	read := `{"type":"video_read_call","id":"vrc_1","call_id":"c1","execution":"client","status":"completed","video_id":"a","start_seconds":0,"end_seconds":2,"modalities":["frames"],"frames":{"fps":1,"size":{"width":160,"height":90}}}`
	want := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"r1","status":"in_progress","tools":[{"type":"video_read","execution":"client"},{"type":"function","name":"f"}],"output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"video_read_call","id":"vrc_1","call_id":"c1","execution":"client","status":"in_progress"}}`,
		`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":` + read + `}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","name":"f","call_id":"c2","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":4,"output_index":1,"item_id":"fc_2","delta":"{}"}`,
		`{"type":"response.completed","sequence_number":5,"response":{"id":"r1","status":"completed","tools":[{"type":"video_read","execution":"client"},{"type":"function","name":"f"}],"output":[` +
			read + `,{"id":"fc_2","type":"function_call","status":"completed","name":"f","call_id":"c2","arguments":"{}"}]}}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if sse := string(p.SSE([]byte(`{"type":"response.in_progress","response":{"id":"r1"}}`))); sse != "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"r1\"}}\n\n" {
		t.Fatalf("SSE = %q", sse)
	}
}

// 客户端把转回去的调用原样带回来时，换成的函数调用参数和模型给的按 JSON 相同（补回推理才认得出）。
func TestRoundTrip(t *testing.T) {
	_, p := convertOK(t, `{"tools":[{"type":"video_read","execution":"client"}]}`, Options{Audio: true})
	for _, args := range []string{
		`{"video_id":"a","start_seconds":1.5,"end_seconds":4,"modalities":["frames","audio"],"fps":0.5,"width":null,"height":null,"crop":{"x":1,"y":2,"width":3,"height":4}}`,
		`{"video_id":"a","start_seconds":0,"end_seconds":3,"modalities":["audio"],"fps":null,"width":null,"height":null,"crop":null}`,
	} {
		item := `{"id":"fc_9","type":"function_call","status":"completed","name":"video_read","call_id":"c9","arguments":` + string(mustJSON(args)) + `}`
		resp := p.Response([]byte(`{"status":"completed","output":[` + item + `]}`))
		call := gjson.GetBytes(resp, "output.0").Raw
		out, _ := convertOK(t, `{"tools":[{"type":"video_read","execution":"client"}],"input":[`+call+`]}`, Options{Audio: true})
		back := gjson.GetBytes(out, "input.0.arguments").String()
		var a, b any
		_ = json.Unmarshal([]byte(args), &a)
		_ = json.Unmarshal([]byte(back), &b)
		if !reflect.DeepEqual(a, b) || gjson.GetBytes(out, "input.0.call_id").String() != "c9" {
			t.Errorf("round trip\n got %s\nwant %s (call %s)", back, args, call)
		}
	}
}

// 模型的视频调用参数不对时这个调用不发，响应改成失败。
func TestProjectorInvalidCall(t *testing.T) {
	_, p := convertOK(t, `{"tools":[{"type":"video_read","execution":"client"}]}`, Options{})
	bad := `{"id":"fc_1","type":"function_call","status":"completed","name":"video_read","call_id":"c1","arguments":"{\"video_id\":\"a\"}"}`
	if out := p.Event([]byte(`{"type":"response.output_item.done","output_index":0,"item":` + bad + `}`)); out != nil {
		t.Fatalf("invalid call sent: %s", out)
	}
	out := p.Event([]byte(`{"type":"response.completed","response":{"status":"completed","output":[` + bad + `]}}`))
	if gjson.GetBytes(out, "type").String() != "response.failed" || gjson.GetBytes(out, "response.status").String() != "failed" ||
		gjson.GetBytes(out, "response.error.code").String() != "server_error" || gjson.GetBytes(out, "response.output.0.name").String() != "video_read" {
		t.Fatalf("completed = %s", out)
	}
	// 没正常完成的调用参数不全时有多少给多少。
	_, p = convertOK(t, `{"tools":[{"type":"video_read","execution":"client"}]}`, Options{})
	cut := `{"id":"fc_1","type":"function_call","status":"incomplete","name":"video_read","call_id":"c1","arguments":"{\"video"}`
	out = p.Response([]byte(`{"status":"incomplete","output":[` + cut + `]}`))
	if got := gjson.GetBytes(out, "output.0").Raw; got != `{"type":"video_read_call","id":"vrc_1","call_id":"c1","execution":"client","status":"incomplete"}` {
		t.Fatalf("incomplete = %s", out)
	}
}

func TestSetRaw(t *testing.T) {
	for _, tc := range []struct{ data, path, value, want string }{
		{`{"a":1,"b":{"c":2}}`, "b.c", `3`, `{"a":1,"b":{"c":3}}`},
		{`{"a":1,"b":{}}`, "b.d", `"x"`, `{"a":1,"b":{"d":"x"}}`},
		{`{"a":1,"b":{ "c":2 }}`, "b.d", `null`, `{"a":1,"b":{ "c":2 ,"d":null}}`},
		{`{ }`, "a", `1`, `{ "a":1}`},
		{`{"a":[{"b":1},{"b":2}]}`, "a.1", `{}`, `{"a":[{"b":1},{}]}`},
	} {
		got, ok := setRaw([]byte(tc.data), tc.path, []byte(tc.value))
		if !ok || string(got) != tc.want {
			t.Errorf("setRaw(%s, %s) = %s %v, want %s", tc.data, tc.path, got, ok, tc.want)
		}
	}
}

func mustJSON(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}
