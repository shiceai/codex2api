package gemini

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/kiro"
)

// asJSON 序列化成紧凑 JSON（不转义 HTML 字符），比较用。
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

func mustParse(t *testing.T, body string) *Request {
	t.Helper()
	req, err := ParseRequest([]byte(body), "my-model", false)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// snake_case 和 camelCase 都认：系统提示、生成参数、思考、工具（Gemini 的 Schema 转 JSON Schema，属性名不动）、
// 工具选择；内置工具去掉。
func TestParseRequestShape(t *testing.T) {
	req := mustParse(t, `{
		"system_instruction": {"parts": [{"text": "be brief"}]},
		"contents": [{"role": "user", "parts": [{"text": "hi"}]}, {"role": "model", "parts": [{"text": "hello"}]},
			{"parts": [{"text": "weather?"}]}],
		"generation_config": {"max_output_tokens": 256, "temperature": 0.2, "thinking_config": {"thinking_budget": 8000, "include_thoughts": true}},
		"tools": [{"function_declarations": [{"name": "get_weather", "description": "Weather.",
			"parameters": {"type": "OBJECT", "properties": {"type": {"type": "STRING", "nullable": true}, "days": {"type": "ARRAY", "items": {"type": "INTEGER"}, "max_items": 3}},
				"required": ["type"], "property_ordering": ["type", "days"]}}]}, {"google_search": {}}, {"codeExecution": {}}],
		"tool_config": {"function_calling_config": {"mode": "ANY", "allowed_function_names": ["get_weather"]}}}`)
	m := req.Messages
	if m.Model != "my-model" || m.MaxTokens != 256 || m.System.Text() != "be brief" || len(m.Messages) != 3 ||
		m.Messages[1].Role != "assistant" || m.Messages[2].Content[0].Text != "weather?" {
		t.Fatalf("messages = %s", asJSON(t, m))
	}
	if asJSON(t, m.Thinking) != `{"type":"enabled","budget_tokens":8000,"display":"summarized"}` || m.CacheControl == nil {
		t.Fatalf("thinking = %s cache %v", asJSON(t, m.Thinking), m.CacheControl)
	}
	if len(m.Tools) != 1 || string(m.ToolChoice) != `{"name":"get_weather","type":"tool"}` {
		t.Fatalf("tools = %s choice %s", asJSON(t, m.Tools), m.ToolChoice)
	}
	var schema map[string]any
	_ = json.Unmarshal(m.Tools[0].InputSchema, &schema)
	if got := asJSON(t, schema); got != `{"properties":{"days":{"items":{"type":"integer"},"maxItems":3,"type":"array"},"type":{"type":"string"}},"required":["type"],"type":"object"}` {
		t.Fatalf("schema = %s", got)
	}
	if strings.Join(req.Dropped, ",") != "tool googleSearch,tool codeExecution" {
		t.Fatalf("dropped = %v", req.Dropped)
	}
}

// 思考参数：thinkingLevel 换成强度（minimal 按 low），thinkingBudget 0 关掉，-1 由模型决定；includeThoughts 决定回不回文字；
// 没写思考参数时不思考。
func TestParseRequestThinking(t *testing.T) {
	cases := []struct{ config, thinking, effort string }{
		{`{"thinkingLevel": "HIGH", "includeThoughts": true}`, `{"type":"adaptive","display":"summarized"}`, "high"},
		{`{"thinking_level": "minimal"}`, `{"type":"adaptive","display":"omitted"}`, "low"},
		{`{"thinkingBudget": 0, "includeThoughts": true}`, `{"type":"disabled"}`, "none"},
		{`{"thinkingBudget": -1}`, `{"type":"adaptive","display":"omitted"}`, ""},
		{`{"includeThoughts": true}`, `{"type":"adaptive","display":"summarized"}`, ""},
		{`{"includeThoughts": false}`, `null`, ""},
	}
	for _, tc := range cases {
		m := mustParse(t, `{"contents": [{"parts": [{"text": "x"}]}], "generationConfig": {"thinkingConfig": `+tc.config+`}}`).Messages
		effort := ""
		if m.OutputConfig != nil {
			effort = m.OutputConfig.Effort
		}
		if asJSON(t, m.Thinking) != tc.thinking || effort != tc.effort {
			t.Errorf("%s: thinking %s effort %q", tc.config, asJSON(t, m.Thinking), effort)
		}
	}
	if m := mustParse(t, `{"contents": [{"parts": [{"text": "x"}]}]}`).Messages; m.Thinking != nil || m.OutputConfig != nil {
		t.Fatal("没写思考参数时不该思考")
	}
}

// 函数调用缺 id 时补上（同一段历史每次相同），结果先按 id、再按名字、再按顺序配；结果带 id 而调用没带时回填给调用。
func TestParseRequestCallIDs(t *testing.T) {
	body := `{"contents": [{"role": "user", "parts": [{"text": "go"}]},
		{"role": "model", "parts": [{"functionCall": {"name": "a", "args": {"x": 1}}}, {"functionCall": {"name": "b"}}]},
		{"role": "user", "parts": [{"functionResponse": {"name": "b", "response": {"output": "B"}}}, {"functionResponse": {"name": "a", "response": {"x": 2}}}]},
		{"role": "model", "parts": [{"functionCall": {"name": "c", "args": "oops"}}]},
		{"role": "user", "parts": [{"functionResponse": {"id": "call_9", "name": "c", "response": {"error": "boom"}}}]},
		{"role": "model", "parts": [{"text": "done"}]},
		{"role": "user", "parts": [{"functionResponse": {"name": "z", "response": {}}}]}]}`
	req := mustParse(t, body)
	m := req.Messages
	calls, results := m.Messages[1].Content, m.Messages[2].Content
	if len(calls) != 2 || calls[0].ID == "" || calls[1].ID == "" || calls[0].ID == calls[1].ID || string(calls[1].Input) != "{}" {
		t.Fatalf("calls = %s", asJSON(t, calls))
	}
	if results[0].ToolUseID != calls[1].ID || string(results[0].ResultContent) != `"B"` ||
		results[1].ToolUseID != calls[0].ID || string(results[1].ResultContent) != `"{\"x\":2}"` {
		t.Fatalf("results = %s", asJSON(t, results))
	}
	if c := m.Messages[3].Content[0]; c.ID != "call_9" || string(c.Input) != "{}" {
		t.Fatalf("回填的 id = %s", asJSON(t, c))
	}
	if r := m.Messages[4].Content[0]; r.ToolUseID != "call_9" || !r.IsError || string(r.ResultContent) != `"boom"` {
		t.Fatalf("出错的结果 = %s", asJSON(t, r))
	}
	if len(m.Messages) != 6 || strings.Join(req.Dropped, ",") != "functionCall args that are not a JSON object,functionResponse without a matching functionCall" {
		t.Fatalf("messages %d dropped %v", len(m.Messages), req.Dropped)
	}
	if again := mustParse(t, body).Messages.Messages[1].Content[0].ID; again != calls[0].ID {
		t.Fatalf("同一段历史补出的 id 应相同：%s %s", again, calls[0].ID)
	}
}

// 模型消息里的签名：签名之前的 thought part 合成一个思考块，redacted 前缀还原，占位签名和没有签名的思考去掉。
func TestParseRequestThoughts(t *testing.T) {
	req := mustParse(t, `{"contents": [{"parts": [{"text": "q"}]},
		{"role": "model", "parts": [{"text": "Let me ", "thought": true}, {"text": "think.", "thought": true},
			{"text": "answer", "thoughtSignature": "sig1"}]},
		{"parts": [{"text": "q2"}]},
		{"role": "model", "parts": [{"functionCall": {"id": "t1", "name": "f"}, "thoughtSignature": "redacted:XYZ"},
			{"text": "", "thoughtSignature": "skip_thought_signature_validator"}, {"text": "dangling", "thought": true}]}]}`)
	got := asJSON(t, []kiro.Content{req.Messages.Messages[1].Content, req.Messages.Messages[3].Content})
	want := `[[{"type":"thinking","thinking":"Let me think.","signature":"sig1"},{"type":"text","text":"answer"}],` +
		`[{"type":"redacted_thinking","data":"XYZ"},{"type":"tool_use","id":"t1","name":"f","input":{}}]]`
	if got != want || strings.Join(req.Dropped, ",") != "thought parts without a thought signature" {
		t.Fatalf("got %s\ndropped %v", got, req.Dropped)
	}
}

// 媒体：图片（inlineData、http 地址）照转，其它换成占位块；函数结果里的图片放进工具结果；Files API 的文件返回 400。
func TestParseRequestMedia(t *testing.T) {
	req := mustParse(t, `{"contents": [{"parts": [{"inline_data": {"mime_type": "image/png", "data": "iVBOR"}},
		{"inlineData": {"mimeType": "application/pdf", "data": "JVBER"}}, {"inlineData": {"mimeType": "audio/wav", "data": "UklG"}},
		{"file_data": {"file_uri": "https://example.com/a.jpg", "mime_type": "image/jpeg"}},
		{"fileData": {"fileUri": "https://www.youtube.com/watch?v=x", "mimeType": "video/mp4"}}]},
		{"role": "model", "parts": [{"functionCall": {"id": "t1", "name": "shot"}}]},
		{"parts": [{"functionResponse": {"id": "t1", "name": "shot", "response": {"output": "ok"},
			"parts": [{"inlineData": {"mimeType": "image/jpeg", "data": "/9j/"}}]}}]}]}`)
	user := req.Messages.Messages[0].Content
	if got := asJSON(t, user); got != `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBOR"}},{"type":"document"},`+
		`{"type":"audio"},{"type":"image","source":{"type":"url","url":"https://example.com/a.jpg"}},{"type":"video"}]` {
		t.Fatalf("user = %s", got)
	}
	if got := string(req.Messages.Messages[2].Content[0].ResultContent); got !=
		`[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"/9j/"}}]` {
		t.Fatalf("result = %s", got)
	}
}

func TestParseRequestErrors(t *testing.T) {
	cases := []struct{ body, want string }{
		{`{"contents": []}`, "contents: at least one content is required"},
		{`{"contents": [{"parts": [{"text": "x"}]}], "cachedContent": "cachedContents/1"}`, "cachedContent: context caching is not supported"},
		{`{"contents": [{"role": "system", "parts": [{"text": "x"}]}]}`, "contents.0.role: must be user or model"},
		{`{"contents": [{"parts": []}]}`, "contents: no content to send"},
		{`{"contents": [{"parts": [{"text": "x"}]}], "generationConfig": {"candidateCount": 2}}`, "candidateCount: only 1"},
		{`{"contents": [{"parts": [{"text": "x"}]}], "generationConfig": {"thinkingConfig": {"thinkingLevel": "huge"}}}`, "thinkingLevel: must be one of"},
		{`{"contents": [{"parts": [{"fileData": {"fileUri": "https://generativelanguage.googleapis.com/v1beta/files/abc"}}]}]}`, "contents.0.parts.0.fileData.fileUri: uploaded files"},
		{`{"contents": [{"parts": [{"fileData": {"fileUri": "gs://bucket/a.png"}}]}]}`, "must be an http(s) URL"},
		{`{"contents": [{"parts": [{"text": "x"}]}], "tools": [{"functionDeclarations": [{"description": "no name"}]}]}`, "tools.0.functionDeclarations.0.name: field required"},
		{`{"contents": "x"}`, "invalid request body"},
	}
	for _, tc := range cases {
		_, err := ParseRequest([]byte(tc.body), "m", false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v，应含 %q", tc.body, err, tc.want)
		}
	}
}

// countTokens 收 contents，也收完整的 generateContentRequest（带系统提示和工具）。
func TestParseCountTokens(t *testing.T) {
	m, err := ParseCountTokens([]byte(`{"contents": [{"parts": [{"text": "hi"}]}]}`), "m")
	if err != nil || len(m.Messages) != 1 {
		t.Fatalf("contents: %v %v", m, err)
	}
	m, err = ParseCountTokens([]byte(`{"generate_content_request": {"model": "models/m", "systemInstruction": {"parts": [{"text": "sys"}]},
		"contents": [{"parts": [{"text": "hi"}]}]}}`), "m")
	if err != nil || m.System.Text() != "sys" {
		t.Fatalf("generateContentRequest: %v %v", m, err)
	}
}
