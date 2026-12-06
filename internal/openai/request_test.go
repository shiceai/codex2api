package openai

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// 消息转换：开头的 system、developer 进系统提示，中间的变成 <system-reminder>；工具调用和结果配对；
// 连续的 tool 消息和其后的 user 合并成一条；采样参数忽略，自动加缓存断点。
func TestParseRequestMessages(t *testing.T) {
	raw := `{"model":"claude-sonnet-4-5","temperature":0.2,"max_completion_tokens":256,"prompt_cache_key":" conv-1 ",
	"messages":[
		{"role":"system","content":"be brief"},
		{"role":"developer","content":[{"type":"text","text":"use tools"}]},
		{"role":"user","content":"weather?"},
		{"role":"assistant","content":null,"reasoning_content":"hmm","tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
			{"id":"call_2","type":"function","function":{"name":"get_time","arguments":"not json"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"sunny"},
		{"role":"tool","tool_call_id":"call_2","content":[{"type":"text","text":"noon"}]},
		{"role":"system","content":"answer in French"},
		{"role":"user","content":[{"type":"text","text":"thanks"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}},
			{"type":"image_url","image_url":"https://example.com/a.png"},{"type":"input_audio","input_audio":{"data":"x","format":"wav"}},
			{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBER"}}]}
	]}`
	req, err := ParseRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	m := req.Messages
	if req.Model != "claude-sonnet-4-5" || req.PromptCacheKey != "conv-1" || m.MaxTokens != 256 || m.Thinking != nil {
		t.Fatalf("request = %+v, messages = %+v", req, m)
	}
	if m.CacheControl == nil || m.CacheControl.Type != "ephemeral" {
		t.Fatalf("应自动加顶层缓存断点：%+v", m.CacheControl)
	}
	if got := m.System.Text(); got != "be brief\nuse tools" {
		t.Fatalf("system = %q", got)
	}
	if len(m.Messages) != 3 {
		t.Fatalf("messages = %d: %+v", len(m.Messages), m.Messages)
	}
	if a := m.Messages[1]; a.Role != "assistant" || len(a.Content) != 2 || a.Content[0].Type != "tool_use" ||
		string(a.Content[0].Input) != `{"city":"Paris"}` || string(a.Content[1].Input) != `{}` {
		t.Fatalf("assistant = %+v", a)
	}
	u := m.Messages[2]
	var types []string
	for _, b := range u.Content {
		types = append(types, b.Type)
	}
	if got := strings.Join(types, ","); got != "tool_result,tool_result,text,text,image,image,audio,document" {
		t.Fatalf("user blocks = %s", got)
	}
	if b := u.Content[1]; b.ToolUseID != "call_2" || string(b.ResultContent) != `"noon"` {
		t.Fatalf("tool_result = %+v", b)
	}
	if b := u.Content[2]; b.Text != "<system-reminder>\nanswer in French\n</system-reminder>" {
		t.Fatalf("reminder = %q", b.Text)
	}
	if s := u.Content[4].Source; s.Type != "base64" || s.MediaType != "image/png" || s.Data != "iVBOR" {
		t.Fatalf("data URL image = %+v", s)
	}
	if s := u.Content[5].Source; s.Type != "url" || s.URL != "https://example.com/a.png" {
		t.Fatalf("http image = %+v", s)
	}
	if u.Content[7].Title != "a.pdf" {
		t.Fatalf("file = %+v", u.Content[7])
	}
	if got := strings.Join(req.Dropped, ";"); got != "reasoning_content in history;tool call arguments that are not a JSON object" {
		t.Fatalf("dropped = %s", got)
	}
}

// 工具：function 工具照转（没有 parameters 时给空对象 schema），其它类型去掉；tool_choice 换成 Messages 的写法。
func TestParseRequestTools(t *testing.T) {
	cases := []struct{ choice, want string }{
		{`"auto"`, `{"type":"auto"}`},
		{`"none"`, `{"type":"none"}`},
		{`"required"`, `{"type":"any"}`},
		{`{"type":"function","function":{"name":"f"}}`, `{"name":"f","type":"tool"}`},
		{`"bogus"`, ``},
	}
	for _, tc := range cases {
		raw := `{"model":"m","messages":[{"role":"user","content":"hi"}],"tool_choice":` + tc.choice + `,
			"tools":[{"type":"function","function":{"name":"f","description":"d"}},{"type":"web_search_preview"}]}`
		req, err := ParseRequest([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		tools := req.Messages.Tools
		if len(tools) != 1 || tools[0].Name != "f" || tools[0].Description != "d" ||
			string(tools[0].InputSchema) != `{"type":"object","properties":{}}` {
			t.Fatalf("tools = %+v", tools)
		}
		if got := string(req.Messages.ToolChoice); got != tc.want {
			t.Errorf("tool_choice %s → %s, want %s", tc.choice, got, tc.want)
		}
	}
}

// reasoning_effort：none 关思考并带 none，minimal 按 low，其余档位照传并要思考文字；不认识的 400。
func TestParseRequestReasoning(t *testing.T) {
	cases := []struct{ effort, thinking, display, out string }{
		{"none", "disabled", "", "none"},
		{"minimal", "adaptive", "summarized", "low"},
		{"High", "adaptive", "summarized", "high"},
		{"xhigh", "adaptive", "summarized", "xhigh"},
		{"max", "adaptive", "summarized", "max"},
	}
	for _, tc := range cases {
		req, err := ParseRequest([]byte(`{"model":"m","reasoning_effort":"` + tc.effort + `","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		m := req.Messages
		if m.Thinking == nil || m.Thinking.Type != tc.thinking || m.Thinking.Display != tc.display || m.OutputConfig.Effort != tc.out {
			t.Errorf("%s → thinking %+v effort %+v", tc.effort, m.Thinking, m.OutputConfig)
		}
	}
}

func TestParseRequestInvalid(t *testing.T) {
	cases := map[string]string{
		`{"messages":[{"role":"user","content":"hi"}]}`:                                                               "model: field required",
		`{"model":"m","messages":[]}`:                                                                                 "messages: at least one message",
		`{"model":"m","n":2,"messages":[{"role":"user","content":"hi"}]}`:                                             "n: only 1",
		`{"model":"m","messages":[{"role":"bot","content":"hi"}]}`:                                                    "messages.0.role",
		`{"model":"m","messages":[{"role":"tool","content":"x"}]}`:                                                    "messages.0.tool_call_id",
		`{"model":"m","messages":[{"role":"system","content":"only system"}]}`:                                        "no content to send",
		`{"model":"m","reasoning_effort":"huge","messages":[{"role":"user","content":"hi"}]}`:                         "reasoning_effort",
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"ftp://x"}}]}]}`:   "messages.0.content.0.image_url.url: must be",
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:,abc"}}]}]}`: "data URL must be base64",
		`{"model":"m","tools":[{"type":"function","function":{}}],"messages":[{"role":"user","content":"hi"}]}`:       "tools.0.function.name",
		`not json`: "invalid request body",
	}
	for raw, want := range cases {
		_, err := ParseRequest([]byte(raw))
		var ie *InvalidError
		if !errors.As(err, &ie) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", raw, err, want)
		}
	}
}

// 转换后的请求能序列化成 Messages 请求体（请求摘要、请求体保存用）。
func TestParseRequestMarshals(t *testing.T) {
	req, err := ParseRequest([]byte(`{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !req.Stream || !req.IncludeUsage || !req.Messages.Stream {
		t.Fatalf("stream flags = %+v", req)
	}
	raw, err := json.Marshal(req.Messages)
	if err != nil || !strings.Contains(string(raw), `"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]`) {
		t.Fatalf("marshal = %s, %v", raw, err)
	}
}
