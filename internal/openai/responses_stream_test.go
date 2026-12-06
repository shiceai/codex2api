package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// responsesEvents 拆出写出的每个事件，检查 event 行和 data 里的 type 一致、sequence_number 递增。
func responsesEvents(t *testing.T, out string) []map[string]any {
	t.Helper()
	var list []map[string]any
	for i, block := range strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n") {
		name, data, _ := strings.Cut(block, "\n")
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &ev); err != nil {
			t.Fatalf("event %q: %v", block, err)
		}
		if name != "event: "+ev["type"].(string) || ev["sequence_number"] != float64(i) {
			t.Fatalf("event %d = %q", i, block)
		}
		list = append(list, ev)
	}
	return list
}

func eventTypes(events []map[string]any) string {
	var types []string
	for _, ev := range events {
		types = append(types, strings.TrimPrefix(ev["type"].(string), "response."))
	}
	return strings.Join(types, ",")
}

// 流式：思考（签名进 encrypted_content）、正文、命名空间函数（参数增量照发）、自定义工具（输入攒齐后发），最后 completed。
func TestResponsesStreamer(t *testing.T) {
	req := mustParseResponses(t, `{"model": "my-model", "input": "x", "include": ["reasoning.encrypted_content"], "instructions": "be brief",
		"tools": [{"type": "namespace", "name": "ns", "tools": [{"type": "function", "name": "spawn"}]}, {"type": "custom", "name": "apply_patch"}]}`)
	var buf bytes.Buffer
	s := NewResponsesStreamer(&buf, req)
	for _, ev := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":999}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hmm."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tooluse_1","name":"ns__spawn","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"tooluse_2","name":"apply_patch","input":{}}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"*** Begin Patch\\n\"}"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6,"cache_creation_input_tokens":2}}`,
		`{"type":"message_stop"}`,
	} {
		s.Chunk([]byte(ev))
	}
	s.Finish()
	s.Finish() // 重复调用不再输出
	events := responsesEvents(t, buf.String())
	want := "created,in_progress," +
		"output_item.added,reasoning_summary_part.added,reasoning_summary_text.delta,reasoning_summary_text.done,reasoning_summary_part.done,output_item.done," +
		"output_item.added,content_part.added,output_text.delta,output_text.done,content_part.done,output_item.done," +
		"output_item.added,function_call_arguments.delta,function_call_arguments.delta,function_call_arguments.done,output_item.done," +
		"output_item.added,custom_tool_call_input.delta,custom_tool_call_input.done,output_item.done,completed"
	if got := eventTypes(events); got != want {
		t.Fatalf("events = %s", got)
	}
	created := events[0]["response"].(map[string]any)
	if created["status"] != "in_progress" || created["instructions"] != "be brief" || len(created["output"].([]any)) != 0 || created["usage"] != nil {
		t.Fatalf("created = %v", created)
	}
	final := events[len(events)-1]["response"].(map[string]any)
	output := asJSON(t, final["output"])
	for _, part := range []string{
		`"encrypted_content":"sig","id":"rs_`, `"summary":[{"text":"Hmm.","type":"summary_text"}],"type":"reasoning"`,
		`"content":[{"annotations":[],"logprobs":[],"text":"Hi","type":"output_text"}],"id":"msg_`, `"role":"assistant","status":"completed","type":"message"`,
		`{"arguments":"{\"a\":1}","call_id":"tooluse_1","id":"fc_`, `"name":"spawn","namespace":"ns","status":"completed","type":"function_call"`,
		`{"call_id":"tooluse_2","id":"ctc_`, `"input":"*** Begin Patch\n","name":"apply_patch","status":"completed","type":"custom_tool_call"`,
	} {
		if !strings.Contains(output, part) {
			t.Errorf("output 缺 %s\n%s", part, output)
		}
	}
	if final["status"] != "completed" || final["model"] != "my-model" || final["store"] != false ||
		asJSON(t, final["usage"]) != `{"input_tokens":18,"input_tokens_details":{"cached_tokens":6},"output_tokens":4,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":22}` {
		t.Fatalf("final = %v", final)
	}
}

// 客户端没要签名时 reasoning 条目不带 encrypted_content，只有签名的思考和 redacted 思考不出条目；
// 要了签名时它们出只带 encrypted_content 的条目（redacted 的加前缀）。
func TestResponsesStreamerSignatures(t *testing.T) {
	events := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"only-sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"REDACTED"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"ok"}}`,
		`{"type":"content_block_stop","index":2}`,
	}
	run := func(body string) []any {
		var buf bytes.Buffer
		s := NewResponsesStreamer(&buf, mustParseResponses(t, body))
		for _, ev := range events {
			s.Chunk([]byte(ev))
		}
		s.Finish()
		list := responsesEvents(t, buf.String())
		return list[len(list)-1]["response"].(map[string]any)["output"].([]any)
	}
	if out := run(`{"model":"m","input":"x"}`); len(out) != 1 || out[0].(map[string]any)["type"] != "message" {
		t.Fatalf("output = %s", asJSON(t, out))
	}
	out := run(`{"model":"m","input":"x","include":["reasoning.encrypted_content"]}`)
	if len(out) != 3 || asJSON(t, out[0].(map[string]any)["encrypted_content"]) != `"only-sig"` ||
		asJSON(t, out[1].(map[string]any)["encrypted_content"]) != `"redacted:REDACTED"` || asJSON(t, out[1].(map[string]any)["summary"]) != `[]` {
		t.Fatalf("output = %s", asJSON(t, out))
	}
}

// 到输出上限是 incomplete；中途出错发 response.failed，之后不再输出。
func TestResponsesStreamerEndings(t *testing.T) {
	req := mustParseResponses(t, `{"model":"m","input":"x"}`)
	var buf bytes.Buffer
	s := NewResponsesStreamer(&buf, req)
	s.Chunk([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`))
	s.Chunk([]byte(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`))
	s.Finish()
	events := responsesEvents(t, buf.String())
	last := events[len(events)-1]
	if last["type"] != "response.incomplete" || asJSON(t, last["response"].(map[string]any)["incomplete_details"]) != `{"reason":"max_output_tokens"}` {
		t.Fatalf("last = %v", last)
	}

	buf.Reset()
	s = NewResponsesStreamer(&buf, req)
	s.Chunk([]byte(`{"type":"message_start"}`))
	s.Chunk([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`))
	s.Error(502, "upstream closed the stream")
	s.Finish()
	events = responsesEvents(t, buf.String())
	last = events[len(events)-1]
	r := last["response"].(map[string]any)
	if eventTypes(events) != "created,in_progress,output_item.added,content_part.added,output_text.delta,output_text.done,content_part.done,output_item.done,failed" ||
		r["status"] != "failed" || asJSON(t, r["error"]) != `{"code":"server_error","message":"upstream closed the stream"}` {
		t.Fatalf("events %s last %v", eventTypes(events), last)
	}
}

// 非流式：Messages 响应的内容块转成输出条目，命名空间工具拆回。
func TestConvertResponsesResponse(t *testing.T) {
	req := mustParseResponses(t, `{"model": "my-model", "input": "x", "include": ["reasoning.encrypted_content"],
		"tools": [{"type": "namespace", "name": "ns", "tools": [{"type": "function", "name": "spawn"}]}]}`)
	raw := `{"content":[{"type":"thinking","thinking":"Hmm.","signature":"sig"},{"type":"text","text":"Hi"},
		{"type":"tool_use","id":"tooluse_1","name":"ns__spawn","input":{"a": 1}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6,"cache_creation_input_tokens":0}}`
	out, err := ConvertResponsesResponse([]byte(raw), req)
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		ID     string           `json:"id"`
		Object string           `json:"object"`
		Status string           `json:"status"`
		Model  string           `json:"model"`
		Output []map[string]any `json:"output"`
		Usage  struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.ID, "resp_") || r.Object != "response" || r.Status != "completed" || r.Model != "my-model" ||
		len(r.Output) != 3 || r.Usage.InputTokens != 16 {
		t.Fatalf("response = %s", out)
	}
	if r.Output[0]["encrypted_content"] != "sig" || r.Output[1]["type"] != "message" ||
		r.Output[2]["name"] != "spawn" || r.Output[2]["namespace"] != "ns" || r.Output[2]["arguments"] != `{"a":1}` {
		t.Fatalf("output = %s", asJSON(t, r.Output))
	}
}
