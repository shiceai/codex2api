package anthropic2responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/convert"
)

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func compact(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

var longTool = "mcp__" + strings.Repeat("very_long_server_name_", 4) + "do_something"

// Claude Code 形态的请求：系统提示去掉归属行，思考按签名回放，工具调用和结果对上，长工具名缩短，图片转 data URL，
// 思考预算转推理强度，会话做缓存路由键。
func TestConvertRequest(t *testing.T) {
	in := `{"model":"claude-sonnet-4-5","max_tokens":32000,"stream":true,
	"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1; cch=abc"},{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}}],
	"thinking":{"type":"enabled","budget_tokens":31999},
	"tools":[{"name":"Read","description":"读文件","input_schema":{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"path":{"type":"string"}}}},
	 {"name":"` + longTool + `","input_schema":{"type":"object"}},
	 {"type":"web_search_20250305","name":"web_search","max_uses":5},
	 {"type":"bash_20250124","name":"bash"}],
	"tool_choice":{"type":"auto","disable_parallel_tool_use":true},
	"messages":[
	 {"role":"user","content":[{"type":"text","text":"看看"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]},
	 {"role":"assistant","content":[
	   {"type":"thinking","thinking":"先读文件","signature":"gAAAAAsig"},
	   {"type":"thinking","thinking":"别处来的","signature":"EqQBCkYIBxgCKkB"},
	   {"type":"text","text":"我来读"},
	   {"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a.go"}},
	   {"type":"tool_use","id":"toolu_2","name":"` + longTool + `","input":{}}]},
	 {"role":"user","content":[
	   {"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"package a"}]},
	   {"type":"tool_result","tool_use_id":"toolu_2","content":"ok","is_error":true},
	   {"type":"text","text":"继续"}]}]}`
	c, err := ConvertRequest([]byte(in), Options{PromptCacheKey: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "claude-sonnet-4-5" || !c.Stream || !c.Thinking || c.Effort != "xhigh" {
		t.Fatalf("meta: %+v", c)
	}
	if strings.Join(c.Skipped, ",") != "tool bash_20250124" {
		t.Fatalf("skipped: %v", c.Skipped)
	}
	short := c.shortName(longTool)
	if len(short) != 64 || c.originalName(short) != longTool {
		t.Fatalf("short name %q", short)
	}
	body := decode(t, c.Body)
	wantInput := `[{"content":[{"text":"You are Claude Code.","type":"input_text"}],"role":"developer","type":"message"},` +
		`{"content":[{"text":"看看","type":"input_text"},{"image_url":"data:image/png;base64,AAA","type":"input_image"}],"role":"user","type":"message"},` +
		`{"encrypted_content":"gAAAAAsig","summary":[{"text":"先读文件","type":"summary_text"}],"type":"reasoning"},` +
		`{"content":[{"text":"我来读","type":"output_text"}],"role":"assistant","type":"message"},` +
		`{"arguments":"{\"path\":\"a.go\"}","call_id":"toolu_1","name":"Read","type":"function_call"},` +
		`{"arguments":"{}","call_id":"toolu_2","name":"` + short + `","type":"function_call"},` +
		`{"call_id":"toolu_1","output":"package a","type":"function_call_output"},` +
		`{"call_id":"toolu_2","output":"ok","type":"function_call_output"},` +
		`{"content":[{"text":"继续","type":"input_text"}],"role":"user","type":"message"}]`
	if got := compact(t, body["input"]); got != wantInput {
		t.Fatalf("input:\n got %s\nwant %s", got, wantInput)
	}
	wantTools := `[{"description":"读文件","name":"Read","parameters":{"properties":{"path":{"type":"string"}},"type":"object"},"strict":false,"type":"function"},` +
		`{"name":"` + short + `","parameters":{"properties":{},"type":"object"},"strict":false,"type":"function"},` +
		`{"type":"web_search"}]`
	if got := compact(t, body["tools"]); got != wantTools {
		t.Fatalf("tools:\n got %s\nwant %s", got, wantTools)
	}
	checks := map[string]string{
		"tool_choice":         `"auto"`,
		"parallel_tool_calls": `false`,
		"reasoning":           `{"effort":"xhigh","summary":"auto"}`,
		"include":             `["reasoning.encrypted_content"]`,
		"max_output_tokens":   `32000`,
		"prompt_cache_key":    `"sess-1"`,
		"store":               `false`,
	}
	for k, want := range checks {
		if got := compact(t, body[k]); got != want {
			t.Errorf("%s: got %s want %s", k, got, want)
		}
	}
}

// 思考设置转推理强度。
func TestEffortOf(t *testing.T) {
	for in, want := range map[string]string{
		`{}`: "|false",
		`{"thinking":{"type":"enabled","budget_tokens":1024}}`:                                   "low|true",
		`{"thinking":{"type":"enabled","budget_tokens":4000}}`:                                   "medium|true",
		`{"thinking":{"type":"enabled","budget_tokens":10000}}`:                                  "high|true",
		`{"thinking":{"type":"enabled","budget_tokens":31999}}`:                                  "xhigh|true",
		`{"thinking":{"type":"enabled","budget_tokens":63999}}`:                                  "max|true",
		`{"thinking":{"type":"adaptive"}}`:                                                       "|true",
		`{"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}}`:                    "xhigh|true",
		`{"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}}`:                      "max|true",
		`{"thinking":{"type":"adaptive"},"output_config":{"effort":"ultra"}}`:                    "|true",
		`{"thinking":{"type":"disabled"}}`:                                                       "low|false",
		`{"output_config":{"effort":"medium"}}`:                                                  "medium|false",
		`{"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"effort":"high"}}`: "high|true",
	} {
		var r request
		_ = json.Unmarshal([]byte(in), &r)
		e, th := effortOf(&r)
		if got := e + "|" + map[bool]string{true: "true", false: "false"}[th]; got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}

// 模型不支持要的强度时往下取最近的一档，没有更低的再往上取；不知道档位或没有认得的档位时原样给。
func TestSupportedEffort(t *testing.T) {
	full := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	for _, c := range []struct {
		effort    string
		supported []string
		want      string
	}{
		{"max", full, "max"},
		{"max", []string{"low", "medium", "high"}, "high"},
		{"xhigh", []string{"low", "medium", "high", "max"}, "high"},
		{"low", []string{"medium", "high"}, "medium"},
		{"max", nil, "max"},
		{"high", []string{"minimal", "turbo"}, "high"},
		{"", []string{"low"}, ""},
	} {
		if got := convert.SupportedEffort(c.effort, efforts, c.supported); got != c.want {
			t.Errorf("%q in %v: got %q want %q", c.effort, c.supported, got, c.want)
		}
	}
	c, err := ConvertRequest([]byte(`{"model":"m","max_tokens":10,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`),
		Options{Efforts: []string{"low", "medium", "high", "xhigh"}})
	if err != nil || c.Effort != "xhigh" || !strings.Contains(string(c.Body), `"effort":"xhigh"`) {
		t.Fatalf("转换时按模型档位取：%v %q %s", err, c.Effort, c.Body)
	}
}

func TestConvertRequestRejects(t *testing.T) {
	for name, in := range map[string]string{
		"no model": `{"messages":[{"role":"user","content":"hi"}]}`,
		"no msgs":  `{"model":"m","messages":[]}`,
		"role":     `{"model":"m","messages":[{"role":"tool","content":"hi"}]}`,
		"empty":    `{"model":"m","messages":[{"role":"user","content":""}]}`,
	} {
		if _, err := ConvertRequest([]byte(in), Options{}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// messages 里 system 角色的消息（Claude Code 把环境信息放在对话中间）转成原位置的 developer 消息，归属行照样去掉。
func TestConvertSystemMessage(t *testing.T) {
	c := converted(t, `{"model":"m","system":"顶层",
	"messages":[{"role":"user","content":"读 note.txt"},
	 {"role":"system","content":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1"},{"type":"text","text":"# Environment"}]},
	 {"role":"assistant","content":"好"},{"role":"system","content":"之后的提醒"}]}`)
	var body struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(c.Body, &body); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range body.Input {
		var texts []string
		for _, p := range it.Content {
			texts = append(texts, p.Text)
		}
		got = append(got, it.Role+":"+strings.Join(texts, "+"))
	}
	if want := "developer:顶层,user:读 note.txt,developer:# Environment,assistant:好,developer:之后的提醒"; strings.Join(got, ",") != want {
		t.Fatalf("input = %v，应为 %s", got, want)
	}
	// 没开思考也要加密思考内容（下一轮补回推理用），但不要思考摘要。
	var top map[string]json.RawMessage
	if err := json.Unmarshal(c.Body, &top); err != nil || string(top["include"]) != `["reasoning.encrypted_content"]` || top["reasoning"] != nil {
		t.Errorf("没开思考：include %s reasoning %s", top["include"], top["reasoning"])
	}
	if _, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"system","content":3}]}`), Options{}); err == nil ||
		!strings.Contains(err.Error(), "messages[1].content") {
		t.Errorf("system 消息的内容不对时应报出位置：%v", err)
	}
}

func converted(t *testing.T, req string) *Converted {
	t.Helper()
	c, err := ConvertRequest([]byte(req), Options{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// 非流式：思考转 thinking 块（签名是加密思考内容），正文、工具调用（工具名还原），用量里读缓存另列。
func TestConvertResponse(t *testing.T) {
	c := converted(t, `{"model":"my-model","thinking":{"type":"enabled","budget_tokens":2000},
		"tools":[{"name":"`+longTool+`","input_schema":{}}],"messages":[{"role":"user","content":"hi"}]}`)
	short := c.shortName(longTool)
	final := `{"status":"completed","output":[
	 {"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q"}},
	 {"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"open_page","url":"u"}},
	 {"type":"web_search_call","id":"ws_3","status":"completed","action":{"type":"search","query":"q2"}},
	 {"type":"reasoning","summary":[{"type":"summary_text","text":"想"}],"encrypted_content":"gAAAAAenc"},
	 {"type":"message","role":"assistant","content":[{"type":"output_text","text":"好的"}]},
	 {"type":"function_call","call_id":"call_1","name":"` + short + `","arguments":"{\"a\":1}"}],
	 "usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":70,"cache_write_tokens":10},"output_tokens":20}}`
	out, err := c.ConvertResponse([]byte(final))
	if err != nil {
		t.Fatal(err)
	}
	v := decode(t, out)
	wantContent := `[{"signature":"gAAAAAenc","thinking":"想","type":"thinking"},{"text":"好的","type":"text"},` +
		`{"id":"call_1","input":{"a":1},"name":"` + longTool + `","type":"tool_use"}]`
	if got := compact(t, v["content"]); got != wantContent {
		t.Fatalf("content:\n got %s\nwant %s", got, wantContent)
	}
	if v["model"] != "my-model" || v["stop_reason"] != "tool_use" || !strings.HasPrefix(v["id"].(string), "msg_") {
		t.Fatalf("head: %s", out)
	}
	// 联网搜索只数动作是搜索的，打开网页不算。
	if got := compact(t, v["usage"]); got != `{"cache_creation_input_tokens":10,"cache_read_input_tokens":70,"input_tokens":20,`+
		`"output_tokens":20,"server_tool_use":{"web_search_requests":2}}` {
		t.Fatalf("usage: %s", got)
	}

	// 客户端没要思考：不带 thinking 块；没完成（输出到上限）是 max_tokens。
	c = converted(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	out, _ = c.ConvertResponse([]byte(`{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[
	 {"type":"reasoning","summary":[],"encrypted_content":"gAAAAAenc"},
	 {"type":"message","content":[{"type":"output_text","text":"x"}]}]}`))
	v = decode(t, out)
	if compact(t, v["content"]) != `[{"text":"x","type":"text"}]` || v["stop_reason"] != "max_tokens" {
		t.Fatalf("no thinking: %s", out)
	}
}

// events 把写出的 SSE 拆成"事件名 data"。
func events(t *testing.T, raw string) []string {
	t.Helper()
	var out []string
	for _, ev := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		name, data, ok := strings.Cut(ev, "\ndata: ")
		if !ok || !strings.HasPrefix(name, "event: ") {
			t.Fatalf("bad event %q", ev)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatalf("event data %q: %v", data, err)
		}
		if v["type"] != strings.TrimPrefix(name, "event: ") {
			t.Fatalf("event name %q vs type %v", name, v["type"])
		}
		delete(v, "type")
		if m, ok := v["message"].(map[string]any); ok {
			delete(m, "id")
		}
		out = append(out, strings.TrimPrefix(name, "event: ")+" "+compact(t, v))
	}
	return out
}

// 流式：思考块（摘要增量、两段之间空行、结束时补签名）、正文块、工具调用块（参数增量；只在结束时给参数的补发），
// 最后 message_delta 和 message_stop。
func TestStreamer(t *testing.T) {
	c := converted(t, `{"model":"my-model","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`)
	var buf bytes.Buffer
	s := c.NewStreamer(&buf)
	for _, ev := range []string{
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.added","item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.reasoning_summary_part.added","item_id":"rs_1","summary_index":0}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"想"}`,
		`{"type":"response.reasoning_summary_part.added","item_id":"rs_1","summary_index":1}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"再想"}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"gAAAAAenc"}}`,
		`{"type":"response.output_item.added","item":{"type":"web_search_call","id":"ws_1"}}`,
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","action":{"type":"search","query":"q"}}}`,
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_2","action":{"type":"find_in_page","pattern":"p"}}}`,
		`{"type":"response.output_item.added","item":{"type":"message","id":"msg_1"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"你"}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"好"}`,
		`{"type":"response.output_item.done","item":{"type":"message","id":"msg_1"}}`,
		`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"p\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"1}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read","arguments":"{\"p\":1}"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"Grep","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5}}}`,
	} {
		s.Event([]byte(ev))
	}
	s.Finish()
	want := []string{
		`message_start {"message":{"content":[],"model":"my-model","role":"assistant","stop_reason":null,"stop_sequence":null,"type":"message","usage":{"input_tokens":0,"output_tokens":0}}}`,
		`content_block_start {"content_block":{"signature":"","thinking":"","type":"thinking"},"index":0}`,
		`content_block_delta {"delta":{"thinking":"想","type":"thinking_delta"},"index":0}`,
		`content_block_delta {"delta":{"thinking":"\n\n","type":"thinking_delta"},"index":0}`,
		`content_block_delta {"delta":{"thinking":"再想","type":"thinking_delta"},"index":0}`,
		`content_block_delta {"delta":{"signature":"gAAAAAenc","type":"signature_delta"},"index":0}`,
		`content_block_stop {"index":0}`,
		`content_block_start {"content_block":{"text":"","type":"text"},"index":1}`,
		`content_block_delta {"delta":{"text":"你","type":"text_delta"},"index":1}`,
		`content_block_delta {"delta":{"text":"好","type":"text_delta"},"index":1}`,
		`content_block_stop {"index":1}`,
		`content_block_start {"content_block":{"id":"call_1","input":{},"name":"Read","type":"tool_use"},"index":2}`,
		`content_block_delta {"delta":{"partial_json":"{\"p\":","type":"input_json_delta"},"index":2}`,
		`content_block_delta {"delta":{"partial_json":"1}","type":"input_json_delta"},"index":2}`,
		`content_block_stop {"index":2}`,
		`content_block_start {"content_block":{"id":"call_2","input":{},"name":"Grep","type":"tool_use"},"index":3}`,
		`content_block_delta {"delta":{"partial_json":"{}","type":"input_json_delta"},"index":3}`,
		`content_block_stop {"index":3}`,
		`message_delta {"delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":4,"input_tokens":6,"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}`,
		`message_stop {}`,
	}
	if got := events(t, buf.String()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// 客户端没要思考：思考不出块；中途出错写 error 事件。
func TestStreamerNoThinkingAndError(t *testing.T) {
	c := converted(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	var buf bytes.Buffer
	s := c.NewStreamer(&buf)
	for _, ev := range []string{
		`{"type":"response.created","response":{}}`,
		`{"type":"response.output_item.added","item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"想"}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"gAAAAAenc"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"hi"}`,
	} {
		s.Event([]byte(ev))
	}
	s.Error(529, "", "overloaded")
	got := events(t, buf.String())
	if len(got) != 4 || !strings.HasPrefix(got[1], "content_block_start") || !strings.Contains(got[1], `"type":"text"`) ||
		got[3] != `error {"error":{"message":"overloaded","type":"overloaded_error"}}` {
		t.Fatalf("got:\n%s", strings.Join(got, "\n"))
	}
}

func TestCountTokens(t *testing.T) {
	n, err := CountTokens([]byte(`{"model":"m","system":"abcd","messages":[{"role":"user","content":"abcdefgh"},
		{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 4000) + `"}}]}]}`))
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := CountTokens([]byte(`{"model":"m","messages":[]}`)); err == nil {
		t.Fatal("expected error")
	}
}
