package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/mockupstream"
)

const (
	videoTools = `[{"type":"video_read","execution":"client"},{"type":"function","name":"f","parameters":{"type":"object"}}]`
	videoAsk   = `{"type":"message","role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"clip"},{"type":"input_text","text":"What happens?"}]}`
	framePNG   = "data:image/png;base64,iVBORw0KGgo="
	audioWAV   = "data:audio/wav;base64,UklGRg=="
)

// sentBody 是假上游最近一次收到的请求体（JSON）。
func sentBody(t *testing.T, up *mockupstream.Server) gjson.Result {
	t.Helper()
	raw, _ := json.Marshal(up.LastBody(testToken))
	return gjson.ParseBytes(raw)
}

// sseData 是 SSE 响应里逐个事件的 data，核对 event 行和 type 一致。
func sseData(t *testing.T, body string) []gjson.Result {
	t.Helper()
	var out []gjson.Result
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		name, data, _ := strings.Cut(block, "\n")
		ev := gjson.Parse(strings.TrimPrefix(data, "data: "))
		if name != "event: "+ev.Get("type").String() {
			t.Fatalf("block %q", block)
		}
		out = append(out, ev)
	}
	return out
}

// 客户端读取的视频：工具和视频引用转成函数，模型的调用转回规范的视频调用（流式不发参数事件），客户端交回的元数据、
// 画面和音频转成函数结果；历史里的调用换回上游的原样（补回推理）。
func TestVideoReadHTTP(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	// 第一轮（非流式）：模型要元数据。
	up.CallTools(testToken, mockupstream.ToolCall{Name: "video_metadata", Arguments: `{"video_id":"clip"}`})
	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-max","tools":`+videoTools+`,"input":[`+videoAsk+`]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("turn 1: %d %s", resp.StatusCode, readBody(resp))
	}
	r1 := gjson.Parse(readBody(resp))
	meta := r1.Get("output.0")
	if meta.Get("type").String() != "video_metadata_call" || !strings.HasPrefix(meta.Get("id").String(), "vmc_mock_") ||
		meta.Get("execution").String() != "client" || meta.Get("video_id").String() != "clip" || meta.Get("call_id").String() == "" {
		t.Fatalf("turn 1 output = %s", r1.Get("output").Raw)
	}
	if r1.Get("tools").Exists() && r1.Get("tools").Raw != videoTools {
		t.Fatalf("tools = %s", r1.Get("tools").Raw)
	}
	sent := sentBody(t, up)
	if names := sent.Get("tools.#.name").Raw; names != `["video_metadata","video_read","f"]` ||
		sent.Get("tools.1.parameters.properties.modalities.items.enum").Raw != `["frames","audio"]` {
		t.Fatalf("sent tools = %s", sent.Get("tools").Raw)
	}
	if p := sent.Get("input.0.content.0"); p.Get("type").String() != "input_text" || !strings.Contains(p.Get("text").String(), `video_id "clip"`) {
		t.Fatalf("sent reference = %s", p.Raw)
	}

	// 第二轮（流式）：交回元数据，模型要读一段画面和音频。
	up.CallTools(testToken, mockupstream.ToolCall{Name: "video_read",
		Arguments: `{"video_id":"clip","start_seconds":0,"end_seconds":2,"modalities":["frames","audio"],"fps":1,"width":null,"height":null,"crop":null}`})
	history := videoAsk + `,` + meta.Raw + `,{"type":"video_metadata_call_output","call_id":"` + meta.Get("call_id").String() +
		`","execution":"client","output":{"duration_seconds":6,"width":320,"height":240,"source_fps":60,"has_audio":true}}`
	resp = doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-max","stream":true,"tools":`+videoTools+`,"input":[`+history+`]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("turn 2: %d %s", resp.StatusCode, readBody(resp))
	}
	var read gjson.Result
	for _, ev := range sseData(t, readBody(resp)) {
		switch typ := ev.Get("type").String(); typ {
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			t.Fatalf("argument event sent: %s", ev.Raw)
		case "response.output_item.added":
			if it := ev.Get("item"); it.Get("type").String() != "video_read_call" || it.Get("status").String() != "in_progress" {
				t.Fatalf("added = %s", ev.Raw)
			}
		case "response.completed":
			read = ev.Get("response.output.0")
		}
	}
	if read.Get("type").String() != "video_read_call" || read.Get("status").String() != "completed" || read.Get("end_seconds").Int() != 2 ||
		read.Get("modalities").Raw != `["frames","audio"]` || read.Get("frames").Raw != `{"fps":1}` {
		t.Fatalf("read call = %s", read.Raw)
	}
	sent = sentBody(t, up)
	if call := sent.Get("input.1"); call.Get("type").String() != "function_call" || call.Get("id").String() != "fc_mock_1_0" ||
		call.Get("name").String() != "video_metadata" {
		t.Fatalf("replayed call should be the upstream original: %s", call.Raw)
	}
	if out := sent.Get("input.2"); out.Get("type").String() != "function_call_output" || !strings.Contains(out.Get("output").String(), `"duration_seconds":6`) {
		t.Fatalf("metadata output = %s", out.Raw)
	}

	// 第三轮：交回画面和音频，模型作答。
	history += `,` + read.Raw + `,{"type":"video_read_call_output","call_id":"` + read.Get("call_id").String() + `","execution":"client","status":"completed",` +
		`"output":{"frames":[{"timestamp_seconds":0,"image_url":"` + framePNG + `"},{"timestamp_seconds":1,"image_url":"` + framePNG + `"}],` +
		`"audio":{"start_seconds":0,"audio_url":"` + audioWAV + `"}}}`
	resp = doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-max","tools":`+videoTools+`,"input":[`+history+`]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("turn 3: %d %s", resp.StatusCode, readBody(resp))
	}
	if got := gjson.Parse(readBody(resp)).Get("output.0.type").String(); got != "message" {
		t.Fatalf("turn 3 output type = %s", got)
	}
	sent = sentBody(t, up)
	if call := sent.Get("input.3"); call.Get("id").String() != "fc_mock_2_0" || call.Get("name").String() != "video_read" {
		t.Fatalf("replayed read call = %s", call.Raw)
	}
	if got := sent.Get("input.4.output.#.type").Raw; got != `["input_text","input_image","input_text","input_image","input_text","input_audio"]` {
		t.Fatalf("read output = %s", sent.Get("input.4").Raw)
	}
}

// 模型收不了音频时读取只能要画面，交回的音频换成说明；请求不合规范时回 400；不带 video_read 的请求不转。
func TestVideoReadFramesOnlyAndErrors(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	out := `{"type":"video_read_call_output","call_id":"c1","execution":"client","status":"completed",` +
		`"output":{"frames":[{"timestamp_seconds":0,"image_url":"` + framePNG + `"}],"audio":{"start_seconds":0,"audio_url":"` + audioWAV + `"}}}`
	call := `{"type":"video_read_call","id":"vrc_x","call_id":"c1","execution":"client","status":"completed","video_id":"clip","start_seconds":0,"end_seconds":1,"modalities":["frames","audio"],"frames":{"fps":1}}`
	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-standard","tools":`+videoTools+`,"input":[`+videoAsk+`,`+call+`,`+out+`]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d %s", resp.StatusCode, readBody(resp))
	}
	sent := sentBody(t, up)
	if enum := sent.Get("tools.1.parameters.properties.modalities.items.enum").Raw; enum != `["frames"]` {
		t.Fatalf("frames-only enum = %s", enum)
	}
	if got := sent.Get("input.2.output.#.type").Raw; got != `["input_text","input_image","input_text"]` ||
		!strings.Contains(sent.Get("input.2.output.2.text").String(), "cannot hear audio") {
		t.Fatalf("output without audio = %s", sent.Get("input.2").Raw)
	}

	before, _ := up.Calls(testToken)
	bad := `{"type":"message","role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-1"}]}`
	resp = doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-standard","tools":`+videoTools+`,"input":[`+bad+`]}`)
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "input[0].content[0].execution") {
		t.Fatalf("bad reference: %d %s", resp.StatusCode, body)
	}
	if after, _ := up.Calls(testToken); after != before {
		t.Fatal("a rejected request reached the upstream")
	}

	// 别的请求原样交给上游（execution 为 server 的照旧交给上游）。
	plain := `{"model":"mock-standard","tools":[{"type":"video_read","execution":"server"}],"input":"hi"}`
	resp = doReq(t, srv, http.MethodPost, "/v1/responses", h, plain)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("server execution: %d %s", resp.StatusCode, readBody(resp))
	}
	if got := sentBody(t, up).Get("tools").Raw; got != `[{"execution":"server","type":"video_read"}]` {
		t.Fatalf("server execution tools changed: %s", got)
	}
}

// WebSocket：增量续接时网关拼回完整对话（记着的是客户端看到的样子）再转；视频调用转回规范的样子发给客户端。
func TestVideoReadWebSocket(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	c := dialResponsesWS(t, srv, importAndKey(t, srv))

	up.CallTools(testToken, mockupstream.ToolCall{Name: "video_metadata", Arguments: `{"video_id":"clip"}`})
	events := wsTurn(t, c, `{"type":"response.create","model":"mock-max","tools":`+videoTools+`,"input":[`+videoAsk+`]}`)
	for _, ev := range events {
		if ev["type"] == "response.function_call_arguments.delta" {
			t.Fatalf("argument event sent: %v", ev)
		}
	}
	id := completedID(t, events)
	raw, _ := json.Marshal(last(events))
	meta := gjson.GetBytes(raw, "response.output.0")
	if meta.Get("type").String() != "video_metadata_call" {
		t.Fatalf("output = %s", raw)
	}

	up.CallTools(testToken, mockupstream.ToolCall{Name: "f", Arguments: `{}`})
	events = wsTurn(t, c, `{"type":"response.create","model":"mock-max","previous_response_id":"`+id+`","tools":`+videoTools+`,"input":[`+
		`{"type":"video_metadata_call_output","call_id":"`+meta.Get("call_id").String()+`","output":"not readable"}]}`)
	raw, _ = json.Marshal(last(events))
	if got := gjson.GetBytes(raw, "response.output.0"); got.Get("type").String() != "function_call" || got.Get("name").String() != "f" {
		t.Fatalf("other functions stay as they are: %s", raw)
	}
	sent := sentBody(t, up)
	if sent.Get("previous_response_id").Exists() || sent.Get("input.#").Int() != 3 ||
		sent.Get("input.1.id").String() != "fc_mock_1_0" || sent.Get("input.2.output").String() != "not readable" {
		t.Fatalf("sent input = %s", sent.Get("input").Raw)
	}
}
