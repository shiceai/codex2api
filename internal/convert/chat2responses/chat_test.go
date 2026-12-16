package chat2responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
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

// 多轮带工具调用的请求：system 改 developer，图片转 input_image，工具调用和结果对上，参数照搬。
func TestConvertRequest(t *testing.T) {
	in := `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"high",
	"max_completion_tokens":100,"temperature":0.2,"prompt_cache_key":"conv-1","parallel_tool_calls":false,
	"response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object"},"strict":true}},
	"tools":[{"type":"function","function":{"name":"get_weather","description":"天气","parameters":{"$schema":"x","properties":{"city":{"type":"string"}}}}}],
	"tool_choice":{"type":"function","function":{"name":"get_weather"}},
	"messages":[
	 {"role":"system","content":"be brief"},
	 {"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA","detail":"low"}}]},
	 {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]},
	 {"role":"tool","tool_call_id":"call_1","content":"晴"},
	 {"role":"assistant","content":"北京晴"}]}`
	c, err := ConvertRequest([]byte(in), Options{PromptCacheKey: "header-session"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "gpt-5" || !c.Stream || !c.IncludeUsage || c.Effort != "high" || c.PromptCacheKey != "conv-1" {
		t.Fatalf("meta: %+v", c)
	}
	body := decode(t, c.Body)
	wantInput := `[{"content":[{"text":"be brief","type":"input_text"}],"role":"developer","type":"message"},` +
		`{"content":[{"text":"看图","type":"input_text"},{"detail":"low","image_url":"data:image/png;base64,AAA","type":"input_image"}],"role":"user","type":"message"},` +
		`{"arguments":"{\"city\":\"北京\"}","call_id":"call_1","name":"get_weather","type":"function_call"},` +
		`{"call_id":"call_1","output":"晴","type":"function_call_output"},` +
		`{"content":[{"text":"北京晴","type":"output_text"}],"role":"assistant","type":"message"}]`
	if got := compact(t, body["input"]); got != wantInput {
		t.Fatalf("input:\n got %s\nwant %s", got, wantInput)
	}
	wantTools := `[{"description":"天气","name":"get_weather","parameters":{"properties":{"city":{"type":"string"}},"type":"object"},"strict":false,"type":"function"}]`
	if got := compact(t, body["tools"]); got != wantTools {
		t.Fatalf("tools: %s", got)
	}
	checks := map[string]string{
		"tool_choice":         `{"name":"get_weather","type":"function"}`,
		"reasoning":           `{"effort":"high","summary":"auto"}`,
		"include":             `["reasoning.encrypted_content"]`,
		"text":                `{"format":{"name":"out","schema":{"type":"object"},"strict":true,"type":"json_schema"}}`,
		"max_output_tokens":   `100`,
		"temperature":         `0.2`,
		"parallel_tool_calls": `false`,
		"store":               `false`,
		"prompt_cache_key":    `"conv-1"`,
	}
	for k, want := range checks {
		if got := compact(t, body[k]); got != want {
			t.Errorf("%s: got %s want %s", k, got, want)
		}
	}
}

// 不写推理强度时也要思考摘要和加密推理（下一轮补回推理用）；none 时不思考，两样都不要。
func TestConvertRequestEncryptedReasoning(t *testing.T) {
	c, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if body := decode(t, c.Body); compact(t, body["include"]) != `["reasoning.encrypted_content"]` || compact(t, body["reasoning"]) != `{"summary":"auto"}` {
		t.Fatalf("默认强度：%s", c.Body)
	}
	c, _ = ConvertRequest([]byte(`{"model":"m","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`), Options{})
	if body := decode(t, c.Body); body["include"] != nil || compact(t, body["reasoning"]) != `{"effort":"none"}` {
		t.Fatalf("none：%s", c.Body)
	}
}

// reasoning_effort 模型不支持时往下取最近的一档，没有更低的再往上取；不知道档位、模型支持时原样给。none 换成 low 后
// 和 low 一样要思考摘要和加密推理。
func TestConvertRequestSupportedEffort(t *testing.T) {
	astra := []string{"low", "medium", "high", "xhigh", "max"}
	for _, c := range []struct {
		effort    string
		supported []string
		want      string
		reasoning string
	}{
		{"none", astra, "low", `{"effort":"low","summary":"auto"}`},
		{"minimal", astra, "low", `{"effort":"low","summary":"auto"}`},
		{"max", []string{"none", "low", "medium", "high"}, "high", `{"effort":"high","summary":"auto"}`},
		{"minimal", []string{"none", "low", "medium"}, "none", `{"effort":"none"}`},
		{"none", []string{"none", "low"}, "none", `{"effort":"none"}`},
		{"none", nil, "none", `{"effort":"none"}`},
		{"turbo", astra, "turbo", `{"effort":"turbo","summary":"auto"}`},
	} {
		got, err := ConvertRequest([]byte(`{"model":"m","reasoning_effort":"`+c.effort+`","messages":[{"role":"user","content":"hi"}]}`),
			Options{Efforts: c.supported})
		if err != nil {
			t.Fatal(err)
		}
		body := decode(t, got.Body)
		if got.Effort != c.want || compact(t, body["reasoning"]) != c.reasoning || (body["include"] == nil) != (c.want == "none") {
			t.Errorf("%q in %v：%q %s", c.effort, c.supported, got.Effort, got.Body)
		}
	}
}

// 请求体没有 prompt_cache_key 时用选项里的（会话头），有时以请求体为准；Converted.PromptCacheKey 只取请求体的。
func TestConvertRequestPromptCacheKey(t *testing.T) {
	c, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), Options{PromptCacheKey: "sess"})
	if err != nil || decode(t, c.Body)["prompt_cache_key"] != "sess" || c.PromptCacheKey != "" {
		t.Fatalf("header key: %v %s", err, c.Body)
	}
	c, _ = ConvertRequest([]byte(`{"model":"m","prompt_cache_key":"body","messages":[{"role":"user","content":"hi"}]}`), Options{PromptCacheKey: "sess"})
	if decode(t, c.Body)["prompt_cache_key"] != "body" || c.PromptCacheKey != "body" {
		t.Fatalf("body key: %s", c.Body)
	}
}

// tool 消息和调用配对：带 ID 的可以隔着别的消息配对；没带 ID 的配紧挨着那批里第一个还没有结果的；同一个 ID 有多个调用、
// 已经有结果、没有这个调用的丢掉；ID 有了结果之后再被新调用用到，照常配对。
func TestConvertRequestToolPairing(t *testing.T) {
	fn := func(id string) string {
		return `{"id":"` + id + `","type":"function","function":{"name":"lookup","arguments":"{}"}}`
	}
	result := func(id, content string) string {
		return `{"role":"tool","tool_call_id":"` + id + `","content":"` + content + `"}`
	}
	in := `{"model":"m","messages":[
	 {"role":"assistant","tool_calls":[{"id":"a","type":"custom","custom":{"name":"patch","input":"diff"}},` + fn("ambiguous") + `]},
	 {"role":"user","content":"continue"},
	 {"role":"assistant","tool_calls":[` + fn("b") + `,` + fn("ambiguous") + `]},
	 ` + result("a", "delayed") + `,{"role":"tool","content":"anonymous"},
	 ` + result("ambiguous", "unassignable") + `,` + result("a", "duplicate") + `,` + result("missing", "orphan") + `,
	 {"role":"assistant","tool_calls":[` + fn("a") + `]},
	 ` + result("a", "reused") + `]}`
	c, err := ConvertRequest([]byte(in), Options{})
	if err != nil {
		t.Fatal(err)
	}
	var outputs []any
	for _, item := range decode(t, c.Body)["input"].([]any) {
		if m := item.(map[string]any); m["output"] != nil {
			outputs = append(outputs, m)
		}
	}
	want := `[{"call_id":"a","output":"delayed","type":"custom_tool_call_output"},` +
		`{"call_id":"b","output":"anonymous","type":"function_call_output"},` +
		`{"call_id":"a","output":"reused","type":"function_call_output"}]`
	if got := compact(t, outputs); got != want {
		t.Fatalf("outputs:\n got %s\nwant %s", got, want)
	}
	// 只有配不上的结果：没有可发的内容。
	if _, err := ConvertRequest([]byte(`{"model":"m","messages":[`+result("x", "orphan")+`]}`), Options{}); err == nil {
		t.Fatal("只有配不上的结果时应报错")
	}
}

// tool 消息的内容是序列化成字符串的内容块数组、带内联图片时，按内容块转（和直接给数组一样）；认不出的照字符串。
func TestConvertRequestSerializedToolImages(t *testing.T) {
	request := func(content string) string {
		return `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"capture","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"c","content":` + content + `}]}`
	}
	output := func(in string) string {
		c, err := ConvertRequest([]byte(in), Options{})
		if err != nil {
			t.Fatal(err)
		}
		return compact(t, decode(t, c.Body)["input"].([]any)[1].(map[string]any)["output"])
	}
	url := "data:image/png;base64,AA=="
	for _, image := range []string{
		`{"type":"image_url","image_url":{"url":"` + url + `","detail":"high"}}`,
		`{"type":"input_image","image_url":"` + url + `","detail":"original"}`,
	} {
		parts := `[{"type":"text","text":"capture"},` + image + `]`
		encoded, _ := json.Marshal(parts)
		typed := output(request(parts))
		if got := output(request(string(encoded))); got != typed || !strings.Contains(got, "input_image") {
			t.Errorf("序列化的 %s：\n got %s\nwant %s", image, got, typed)
		}
	}
	for _, text := range []string{
		"[broken",
		`[{"type":"text","text":"example"}]`,
		`[{"type":"input_image","image_url":"https://example.com/img.png"}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,AA==","status":"example"}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,AA=="},{"type":"other"}]`,
		`[{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":"huge"}]`,
	} {
		encoded, _ := json.Marshal(text)
		if got, want := output(request(string(encoded))), string(encoded); got != want {
			t.Errorf("%s 应照字符串：got %s", text, got)
		}
	}
}

// 表达不了的请求回错误。
func TestConvertRequestRejects(t *testing.T) {
	for name, in := range map[string]string{
		"no model":  `{"messages":[{"role":"user","content":"hi"}]}`,
		"no msgs":   `{"model":"m","messages":[]}`,
		"n":         `{"model":"m","n":2,"messages":[{"role":"user","content":"hi"}]}`,
		"functions": `{"model":"m","functions":[{"name":"f"}],"messages":[{"role":"user","content":"hi"}]}`,
		"audio":     `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`,
		"function":  `{"model":"m","messages":[{"role":"function","name":"f","content":"x"}]}`,
		"empty":     `{"model":"m","messages":[{"role":"user","content":""}]}`,
	} {
		if _, err := ConvertRequest([]byte(in), Options{}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// 非流式：正文、思考摘要、工具调用、引用和用量。
func TestConvertResponse(t *testing.T) {
	final := `{"id":"resp_1","created_at":1700000000,"status":"completed","output":[
	 {"type":"reasoning","summary":[{"type":"summary_text","text":"想一想"},{"type":"summary_text","text":"再想"}]},
	 {"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好","annotations":[]},
	   {"type":"output_text","text":"见 A","annotations":[{"type":"url_citation","url":"https://a","title":"A","start_index":2,"end_index":3}]}]},
	 {"type":"function_call","call_id":"call_9","name":"f","arguments":"{}"}],
	 "usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":6,"output_tokens_details":{"reasoning_tokens":2}}}`
	out, err := ConvertResponse([]byte(final), "my-model")
	if err != nil {
		t.Fatal(err)
	}
	v := decode(t, out)
	choice := v["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if v["model"] != "my-model" || v["object"] != "chat.completion" || !strings.HasPrefix(v["id"].(string), "chatcmpl-") ||
		v["created"].(float64) != 1700000000 {
		t.Fatalf("head: %s", out)
	}
	if msg["content"] != "你好见 A" || msg["reasoning_content"] != "想一想\n\n再想" || choice["finish_reason"] != "tool_calls" {
		t.Fatalf("message: %s", out)
	}
	if got := compact(t, msg["tool_calls"]); got != `[{"function":{"arguments":"{}","name":"f"},"id":"call_9","type":"function"}]` {
		t.Fatalf("tool_calls: %s", got)
	}
	if got := compact(t, msg["annotations"]); got != `[{"type":"url_citation","url_citation":{"end_index":5,"start_index":4,"title":"A","url":"https://a"}}]` {
		t.Fatalf("annotations: %s", got)
	}
	if got := compact(t, v["usage"]); got != `{"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":2},"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":4},"total_tokens":16}` {
		t.Fatalf("usage: %s", got)
	}

	incomplete := `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`
	out, _ = ConvertResponse([]byte(incomplete), "m")
	if choice := decode(t, out)["choices"].([]any)[0].(map[string]any); choice["finish_reason"] != "length" {
		t.Fatalf("incomplete: %s", out)
	}
}

// chunks 取出写出的每块 data（[DONE] 原样）。
func chunks(t *testing.T, raw string) []string {
	t.Helper()
	var out []string
	for _, ev := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		data, ok := strings.CutPrefix(ev, "data: ")
		if !ok {
			t.Fatalf("bad event %q", ev)
		}
		out = append(out, data)
	}
	return out
}

// 流式：role、思考摘要（两段之间空行）、正文、工具调用（参数增量和只在结束时给参数的）、finish_reason、用量、[DONE]。
func TestStreamer(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, "my-model", true)
	for _, ev := range []string{
		`{"type":"response.created","response":{"id":"resp_1","created_at":1700000000}}`,
		`{"type":"response.reasoning_summary_part.added","summary_index":0}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"想"}`,
		`{"type":"response.reasoning_summary_part.added","summary_index":1}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"再想"}`,
		`{"type":"response.output_text.delta","delta":"你好"}`,
		`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"a"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"x\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"1}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"a","arguments":"{\"x\":1}"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"b","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":3,"output_tokens":4}}}`,
	} {
		s.Event([]byte(ev))
	}
	s.Finish()
	got := chunks(t, buf.String())
	var deltas []string
	for _, c := range got[:len(got)-2] {
		v := decode(t, []byte(c))
		if v["model"] != "my-model" || v["created"].(float64) != 1700000000 {
			t.Fatalf("chunk head: %s", c)
		}
		choice := v["choices"].([]any)[0].(map[string]any)
		deltas = append(deltas, compact(t, choice["delta"])+"|"+compact(t, choice["finish_reason"]))
	}
	want := []string{
		`{"content":"","role":"assistant"}|null`,
		`{"reasoning_content":"想"}|null`,
		`{"reasoning_content":"\n\n"}|null`,
		`{"reasoning_content":"再想"}|null`,
		`{"content":"你好"}|null`,
		`{"tool_calls":[{"function":{"arguments":"","name":"a"},"id":"call_1","index":0,"type":"function"}]}|null`,
		`{"tool_calls":[{"function":{"arguments":"{\"x\":"},"index":0}]}|null`,
		`{"tool_calls":[{"function":{"arguments":"1}"},"index":0}]}|null`,
		`{"tool_calls":[{"function":{"arguments":"","name":"b"},"id":"call_2","index":1,"type":"function"}]}|null`,
		`{"tool_calls":[{"function":{"arguments":"{}"},"index":1}]}|null`,
		`{}|"tool_calls"`,
	}
	if strings.Join(deltas, "\n") != strings.Join(want, "\n") {
		t.Fatalf("deltas:\n%s\nwant:\n%s", strings.Join(deltas, "\n"), strings.Join(want, "\n"))
	}
	usage := decode(t, []byte(got[len(got)-2]))
	if compact(t, usage["choices"]) != `[]` || usage["usage"].(map[string]any)["total_tokens"].(float64) != 7 || got[len(got)-1] != "[DONE]" {
		t.Fatalf("tail: %v", got[len(got)-2:])
	}
}

// 中途出错：错误块后面跟 [DONE]。
func TestStreamerError(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, "m", false)
	s.Event([]byte(`{"type":"response.output_text.delta","delta":"hi"}`))
	s.Error(429, "", "slow down")
	got := chunks(t, buf.String())
	if len(got) != 4 || got[3] != "[DONE]" || !strings.Contains(got[2], `"type":"rate_limit_error"`) || !strings.Contains(got[2], `"code":null`) {
		t.Fatalf("got %v", got)
	}
	// 上游给了错误代码（请求本身的问题）时带上。
	buf.Reset()
	s = NewStreamer(&buf, "m", false)
	s.Error(400, "context_length_exceeded", "too long")
	if got := chunks(t, buf.String()); len(got) != 2 || !strings.Contains(got[0], `"code":"context_length_exceeded"`) {
		t.Fatalf("got %v", got)
	}
}
