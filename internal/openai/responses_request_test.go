package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func mustParseResponses(t *testing.T, body string) *ResponsesRequest {
	t.Helper()
	req, err := ParseResponsesRequest([]byte(body))
	if err != nil {
		t.Fatalf("ParseResponsesRequest: %v", err)
	}
	return req
}

// asJSON 序列化成一行 JSON，不转义 <、>（期望值里直接写 <system-reminder>）。
func asJSON(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// Codex 的请求形态：系统提示在 instructions 和开头的 developer 消息里，工具有函数、命名空间和内置工具，带 reasoning、
// include 和 prompt_cache_key；历史里有 reasoning（摘要加签名）、命名空间工具调用和结果，对话中间还有 developer 消息。
func TestParseResponsesCodexShape(t *testing.T) {
	req := mustParseResponses(t, `{
		"model": "claude-sonnet-5-5", "stream": true, "store": false, "parallel_tool_calls": true,
		"instructions": "Base instructions.",
		"include": ["reasoning.encrypted_content"], "prompt_cache_key": " sess-1 ", "reasoning": {"effort": "high", "summary": "auto"},
		"input": [
			{"type": "message", "role": "developer", "content": [{"type": "input_text", "text": "You are a coding agent."}]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "<environment_context/>"}]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "spawn a helper"}]},
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "Plan."}], "content": null, "encrypted_content": "SIG_A"},
			{"type": "function_call", "id": "fc_1", "call_id": "call_1", "namespace": "multi_agent_v1", "name": "spawn_agent", "arguments": "{\"task\":\"x\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "agent-7"},
			{"type": "message", "role": "developer", "content": [{"type": "input_text", "text": "Sandbox changed."}]},
			{"type": "web_search_call", "id": "ws_1"}
		],
		"tools": [
			{"type": "function", "name": "exec_command", "description": "Run a command.", "strict": false,
			 "parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}, "required": ["cmd"]}},
			{"type": "namespace", "name": "multi_agent_v1", "description": "Sub-agents.", "tools": [
				{"type": "function", "name": "spawn_agent", "description": "Spawn.", "parameters": {"type": "object", "properties": {"task": {"type": "string"}}}},
				{"type": "custom", "name": "send_patch", "format": {"type": "text"}}
			]},
			{"type": "web_search", "external_web_access": false}
		],
		"tool_choice": "auto"
	}`)
	if req.Model != "claude-sonnet-5-5" || !req.Stream || req.PromptCacheKey != "sess-1" || !req.EncryptedReasoning {
		t.Fatalf("model/stream/cache key/encrypted = %q %v %q %v", req.Model, req.Stream, req.PromptCacheKey, req.EncryptedReasoning)
	}
	m := req.Messages
	if m.System.Text() != "Base instructions.\nYou are a coding agent." || m.CacheControl == nil || !m.Stream {
		t.Fatalf("system %q cache %+v", m.System.Text(), m.CacheControl)
	}
	want := `[{"role":"user","content":[{"type":"text","text":"<environment_context/>"},{"type":"text","text":"spawn a helper"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"Plan.","signature":"SIG_A"},` +
		`{"type":"tool_use","id":"call_1","name":"multi_agent_v1__spawn_agent","input":{"task":"x"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"agent-7"},` +
		`{"type":"text","text":"<system-reminder>\nSandbox changed.\n</system-reminder>"}]}]`
	if got := asJSON(t, m.Messages); got != want {
		t.Fatalf("messages = %s", got)
	}
	var names []string
	for _, tool := range m.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "exec_command,multi_agent_v1__spawn_agent,multi_agent_v1__send_patch" ||
		string(m.Tools[2].InputSchema) != string(customSchema) {
		t.Fatalf("tools = %s", asJSON(t, m.Tools))
	}
	if got := asJSON(t, req.Tools); got != `{"multi_agent_v1__send_patch":{"Namespace":"multi_agent_v1","Name":"send_patch","Custom":true},`+
		`"multi_agent_v1__spawn_agent":{"Namespace":"multi_agent_v1","Name":"spawn_agent","Custom":false}}` {
		t.Fatalf("Tools = %s", got)
	}
	if string(m.ToolChoice) != `{"type":"auto"}` || m.Thinking == nil || m.Thinking.Type != "adaptive" || m.Thinking.Display != "summarized" ||
		m.OutputConfig.Effort != "high" {
		t.Fatalf("tool choice %s thinking %+v output %+v", m.ToolChoice, m.Thinking, m.OutputConfig)
	}
	if strings.Join(req.Dropped, ",") != "web_search_call item,tool type web_search" {
		t.Fatalf("dropped = %v", req.Dropped)
	}
	// 回显请求参数，没给的用默认值。
	if asJSON(t, req.Echo["instructions"]) != `"Base instructions."` || asJSON(t, req.Echo["tool_choice"]) != `"auto"` ||
		req.Echo["max_output_tokens"] != nil || asJSON(t, req.Echo["reasoning"]) != `{"effort":"high","summary":"auto"}` ||
		asJSON(t, req.Echo["text"]) != `{"format":{"type":"text"}}` {
		t.Fatalf("echo = %s", asJSON(t, req.Echo))
	}
}

// reasoning 条目：带签名的转成思考块（文字取 summary，没有时取 content）；redacted 的转回 redacted_thinking；
// 不带签名的去掉。工具结果里的图片照转，坏参数用空对象。
func TestParseResponsesReasoning(t *testing.T) {
	req := mustParseResponses(t, `{"model": "claude-opus-5-5", "input": [
		{"role": "user", "content": "q1"},
		{"type": "reasoning", "summary": [{"type": "summary_text", "text": "think A"}, {"type": "summary_text", "text": "think B"}], "encrypted_content": "SIG_C"},
		{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "calling"}]},
		{"type": "function_call", "call_id": "toolu_1", "name": "read", "arguments": "{}"},
		{"type": "function_call_output", "call_id": "toolu_1", "output": [{"type": "input_text", "text": "line1"}, {"type": "input_image", "image_url": "data:image/png;base64,AAAA"}]},
		{"type": "reasoning", "summary": [], "content": [{"type": "reasoning_text", "text": "raw"}], "encrypted_content": "SIG_D"},
		{"type": "reasoning", "summary": [], "encrypted_content": "redacted:REDACTED=="},
		{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "done"}]},
		{"role": "user", "content": "q2"},
		{"type": "function_call", "call_id": "call_2", "name": "read", "arguments": "not json"},
		{"type": "reasoning", "summary": [{"type": "summary_text", "text": "unsigned"}]},
		{"type": "function_call_output", "call_id": "call_2"}
	]}`)
	want := `[{"role":"user","content":[{"type":"text","text":"q1"}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"think A\n\nthink B","signature":"SIG_C"},{"type":"text","text":"calling"},` +
		`{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"line1"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"raw","signature":"SIG_D"},{"type":"redacted_thinking","data":"REDACTED=="},` +
		`{"type":"text","text":"done"}]},` +
		`{"role":"user","content":[{"type":"text","text":"q2"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_2","name":"read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_2","content":""}]}]`
	if got := asJSON(t, req.Messages.Messages); got != want {
		t.Fatalf("messages = %s", got)
	}
	if strings.Join(req.Dropped, ",") != "tool call arguments that are not a JSON object,reasoning item without encrypted_content" {
		t.Fatalf("dropped = %v", req.Dropped)
	}
	if req.EncryptedReasoning || req.Messages.Thinking != nil {
		t.Fatal("没要 reasoning.encrypted_content、没给 reasoning.effort")
	}
}

// 自定义工具：声明转成带 input 参数的函数（语法写进说明），调用的输入文本放进 {"input": 文本}；tool_choice 指定自定义工具。
// 采样参数、结构化输出忽略，max_output_tokens 照转。
func TestParseResponsesCustomTool(t *testing.T) {
	req := mustParseResponses(t, `{"model": "m", "input": [
		{"role": "user", "content": [{"type": "input_text", "text": "patch it"}, {"type": "input_file", "filename": "a.pdf", "file_data": "x"}]},
		{"type": "custom_tool_call", "call_id": "call_9", "name": "apply_patch", "input": "*** Begin Patch\n*** End Patch"},
		{"type": "custom_tool_call_output", "call_id": "call_9", "output": "ok"}
	], "tools": [{"type": "custom", "name": "apply_patch", "description": "Edit files.",
		"format": {"type": "grammar", "syntax": "lark", "definition": "start: \"x\""}}],
		"tool_choice": {"type": "custom", "name": "apply_patch"},
		"max_output_tokens": 512, "temperature": 0.2, "top_p": 0.9,
		"text": {"format": {"type": "json_schema", "name": "out", "schema": {"type": "object"}}}}`)
	m := req.Messages
	want := `[{"role":"user","content":[{"type":"text","text":"patch it"},{"type":"document","title":"a.pdf"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_9","name":"apply_patch","input":{"input":"*** Begin Patch\n*** End Patch"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_9","content":"ok"}]}]`
	if got := asJSON(t, m.Messages); got != want {
		t.Fatalf("messages = %s", got)
	}
	if len(m.Tools) != 1 || m.Tools[0].Description != "Edit files.\n\nThe input must follow this lark grammar:\nstart: \"x\"" {
		t.Fatalf("tools = %s", asJSON(t, m.Tools))
	}
	if string(m.ToolChoice) != `{"name":"apply_patch","type":"tool"}` || m.MaxTokens != 512 {
		t.Fatalf("tool choice %s max tokens %d", m.ToolChoice, m.MaxTokens)
	}
	if strings.Join(req.Dropped, ",") != "text.format json_schema" || asJSON(t, req.Echo["temperature"]) != "0.2" {
		t.Fatalf("dropped %v echo %s", req.Dropped, asJSON(t, req.Echo))
	}
}

// Codex 对它认识的 GPT 模型（代码模式）：顶层 tools 为空，工具放在 input 的 additional_tools 条目里，装在默认命名空间
// functions 下（自定义工具 exec、函数 wait）；默认命名空间的工具就是顶层工具，名字不加前缀，回给客户端时不带命名空间。
func TestParseResponsesAdditionalTools(t *testing.T) {
	req := mustParseResponses(t, `{"model": "gpt-5.6-luna", "tools": [], "input": [
		{"type": "additional_tools", "id": "at_1", "role": "developer", "tools": [{"type": "namespace", "name": "functions", "description": "", "tools": [
			{"type": "custom", "name": "exec", "description": "Run JavaScript.", "format": {"type": "grammar", "syntax": "lark", "definition": "start: /.+/"}},
			{"type": "function", "name": "wait", "description": "Wait.", "strict": false, "parameters": {"type": "object", "properties": {"cell_id": {"type": "string"}}}}]}]},
		{"role": "user", "content": "list files"},
		{"type": "custom_tool_call", "call_id": "call_1", "name": "exec", "input": "text(1)"},
		{"type": "custom_tool_call_output", "call_id": "call_1", "output": "1"}
	]}`)
	m := req.Messages
	if len(m.Tools) != 2 || m.Tools[0].Name != "exec" || m.Tools[1].Name != "wait" || string(m.Tools[0].InputSchema) != string(customSchema) {
		t.Fatalf("tools = %s", asJSON(t, m.Tools))
	}
	if got := asJSON(t, req.Tools); got != `{"exec":{"Namespace":"","Name":"exec","Custom":true}}` {
		t.Fatalf("Tools = %s", got)
	}
	want := `[{"role":"user","content":[{"type":"text","text":"list files"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"exec","input":{"input":"text(1)"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"1"}]}]`
	if got := asJSON(t, m.Messages); got != want {
		t.Fatalf("messages = %s", got)
	}
	var buf bytes.Buffer
	s := NewResponsesStreamer(&buf, req)
	s.Chunk([]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tooluse_1","name":"exec","input":{}}}`))
	s.Chunk([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"text(2)\"}"}}`))
	s.Finish()
	if out := buf.String(); !strings.Contains(out, `"call_id":"tooluse_1"`) || !strings.Contains(out, `"input":"text(2)"`) ||
		!strings.Contains(out, `"type":"custom_tool_call"`) || strings.Contains(out, `"namespace"`) {
		t.Fatalf("stream = %s", out)
	}
}

// 字符串 input 是一条用户消息；reasoning.effort 为 none 时关掉思考。
func TestParseResponsesStringInput(t *testing.T) {
	req := mustParseResponses(t, `{"model": "m", "input": "hello", "reasoning": {"effort": "none"}}`)
	m := req.Messages
	if asJSON(t, m.Messages) != `[{"role":"user","content":[{"type":"text","text":"hello"}]}]` ||
		m.Thinking == nil || m.Thinking.Type != "disabled" {
		t.Fatalf("messages %s thinking %+v", asJSON(t, m.Messages), m.Thinking)
	}
}

func TestParseResponsesErrors(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`not json`, "invalid request body"},
		{`{"input": "x"}`, "model: field required"},
		{`{"model": "m", "input": "x", "previous_response_id": "resp_1"}`, "previous_response_id: stored responses are not supported"},
		{`{"model": "m", "input": "x", "conversation": "conv_1"}`, "conversation: stored conversations are not supported"},
		{`{"model": "m", "input": "x", "background": true}`, "background: background responses are not supported"},
		{`{"model": "m", "input": ""}`, "input: must not be empty"},
		{`{"model": "m"}`, "input: must be a string or an array of input items"},
		{`{"model": "m", "input": [{"type": "item_reference", "id": "msg_1"}]}`, "input.0: item_reference needs stored items"},
		{`{"model": "m", "input": [{"type": "web_search_call"}]}`, "input: no content to send"},
		{`{"model": "m", "input": [{"role": "tool", "content": "x"}]}`, "input.0.role: must be system, developer, user or assistant"},
		{`{"model": "m", "input": [{"type": "function_call_output", "output": "x"}]}`, "input.0.call_id: field required"},
		{`{"model": "m", "input": [{"type": "function_call", "call_id": "c"}]}`, "input.0.name: field required"},
		{`{"model": "m", "input": [{"role": "user", "content": [{"type": "input_image", "file_id": "file_1"}]}]}`, "input.0.content.0.file_id: uploaded files"},
		{`{"model": "m", "input": [{"role": "user", "content": [{"type": "input_image", "image_url": "ftp://x"}]}]}`, "input.0.content.0.image_url: must be an http(s) URL"},
		{`{"model": "m", "input": [{"role": "user", "content": 5}]}`, "input.0.content: must be a string or an array"},
		{`{"model": "m", "input": "x", "reasoning": {"effort": "huge"}}`, "reasoning.effort: must be one of"},
		{`{"model": "m", "input": "x", "text": {"format": {"type": "xml"}}}`, "text.format.type: must be text, json_object or json_schema"},
		{`{"model": "m", "input": "x", "max_output_tokens": 0}`, "max_output_tokens: must be at least 1"},
		{`{"model": "m", "input": "x", "tools": [{"type": "function"}]}`, "tools.0.name: field required"},
		{`{"model": "m", "input": "x", "tools": [{"type": "namespace", "name": "ns", "tools": [{"type": "function"}]}]}`, "tools.0.tools.0.name: field required"},
	} {
		_, err := ParseResponsesRequest([]byte(tc.body))
		var inv *InvalidError
		if !errors.As(err, &inv) || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: err = %v，应以 %q 开头", tc.body, err, tc.want)
		}
	}
}
