package kiro

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// build 解析 Messages 请求并转换，返回 Kiro 请求和请求体（gjson 方便取字段）。
func build(t *testing.T, body string) (*Request, gjson.Result) {
	t.Helper()
	req, err := ParseMessagesRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	out, err := BuildRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := out.MarshalBody()
	if err != nil {
		t.Fatal(err)
	}
	return out, gjson.ParseBytes(raw)
}

// 系统提示放在历史最前面一问一答；CLI 端点的形态：origin KIRO_CLI、没有 agentContinuationId、
// 历史里的用户消息不带 modelId、当前消息带 modelId 和 envState；模型名规范化。
func TestBuildRequestBasics(t *testing.T) {
	out, b := build(t, `{
		"model": "claude-sonnet-4-5-20250929", "max_tokens": 1024,
		"system": [{"type":"text","text":"You are Claude Code."},{"type":"text","text":"Be brief."}],
		"messages": [
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[{"type":"text","text":"hello"}]},
			{"role":"user","content":[{"type":"text","text":"how are you?"}]}
		]}`)
	if out.Model != "claude-sonnet-4.5" || out.clientModel != "claude-sonnet-4-5-20250929" {
		t.Fatalf("模型：%q %q", out.Model, out.clientModel)
	}
	s := b.Get("conversationState")
	if s.Get("agentTaskType").String() != "vibe" || s.Get("chatTriggerType").String() != "MANUAL" || s.Get("agentContinuationId").Exists() {
		t.Fatalf("会话字段：%s", s)
	}
	h := s.Get("history").Array()
	if len(h) != 4 {
		t.Fatalf("历史应为 4 条（系统提示一问一答 + 一轮对话）：%s", s.Get("history"))
	}
	sys := h[0].Get("userInputMessage.content").String()
	if !strings.HasPrefix(sys, "<client_system_prompt>\nYou are Claude Code.\nBe brief.\n</client_system_prompt>") {
		t.Fatalf("系统提示：%q", sys)
	}
	if h[1].Get("assistantResponseMessage.content").String() != clientSystemAck {
		t.Fatalf("系统提示的确认：%s", h[1])
	}
	if h[2].Get("userInputMessage.content").String() != "hi" || h[2].Get("userInputMessage.modelId").Exists() ||
		h[2].Get("userInputMessage.origin").String() != "KIRO_CLI" || h[2].Get("userInputMessage.userInputMessageContext").Exists() {
		t.Fatalf("历史用户消息：%s", h[2])
	}
	cur := s.Get("currentMessage.userInputMessage")
	if cur.Get("content").String() != "how are you?" || cur.Get("modelId").String() != "claude-sonnet-4.5" ||
		cur.Get("origin").String() != "KIRO_CLI" || cur.Get("userInputMessageContext.envState.operatingSystem").String() != "macos" {
		t.Fatalf("当前消息：%s", cur)
	}
	if b.Get("profileArn").Exists() || b.Get("additionalModelRequestFields").Exists() {
		t.Fatalf("API Key 不带 profileArn，没要思考不带强度：%s", b)
	}
	if out.InputEstimate <= 0 {
		t.Fatal("应有输入估算")
	}
}

// 工具调用和结果：历史里的调用进 toolUses，当前消息的结果进 context.toolResults；不合规的 id 换成确定性的合法 id，
// 调用和结果一致；服务端工具去掉；空描述用名字。
func TestBuildRequestTools(t *testing.T) {
	out, b := build(t, `{
		"model": "claude-sonnet-5-5",
		"tools": [
			{"name":"Read","description":"Read a file","input_schema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"path":{"type":"string"},"n":{"type":"integer","exclusiveMinimum":0}},"required":["path"]}},
			{"name":"Noop","input_schema":{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}}]}},
			{"type":"web_search_20250305","name":"web_search","max_uses":5}
		],
		"messages": [
			{"role":"user","content":"read a.txt"},
			{"role":"assistant","content":[{"type":"text","text":"Reading."},{"type":"tool_use","id":"call.1","name":"Read","input":{"path":"a.txt"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call.1","content":[{"type":"text","text":"file body"}]}]}
		]}`)
	s := b.Get("conversationState")
	use := s.Get("history.1.assistantResponseMessage.toolUses.0")
	id := use.Get("toolUseId").String()
	if !strings.HasPrefix(id, "toolu_") || len(id) != 64 || use.Get("name").String() != "Read" || use.Get("input.path").String() != "a.txt" {
		t.Fatalf("历史工具调用：%s", use)
	}
	res := s.Get("currentMessage.userInputMessage.userInputMessageContext.toolResults.0")
	if res.Get("toolUseId").String() != id || res.Get("content.0.text").String() != "file body" || res.Get("status").String() != "success" {
		t.Fatalf("工具结果：%s", res)
	}
	tools := s.Get("currentMessage.userInputMessage.userInputMessageContext.tools").Array()
	if len(tools) != 2 {
		t.Fatalf("服务端工具应去掉：%d 个", len(tools))
	}
	read := tools[0].Get("toolSpecification")
	if read.Get("inputSchema.json.$schema").Exists() || read.Get("inputSchema.json.properties.n.exclusiveMinimum").Exists() ||
		read.Get("inputSchema.json.additionalProperties").Bool() != true {
		t.Fatalf("schema 规范化：%s", read)
	}
	noop := tools[1].Get("toolSpecification")
	if noop.Get("description").String() != "Noop" || noop.Get("inputSchema.json.anyOf").Exists() ||
		!noop.Get("inputSchema.json.properties.a").Exists() || noop.Get("inputSchema.json.type").String() != "object" {
		t.Fatalf("空描述和顶层组合关键字：%s", noop)
	}
	if len(out.Dropped) != 1 || !strings.Contains(out.Dropped[0], "web_search") {
		t.Fatalf("应记下去掉的服务端工具：%v", out.Dropped)
	}
}

// 没有结果的工具调用补"被中断"的结果；当前消息里重复、孤立的结果去掉；历史里用过、这次没声明的工具补占位定义；
// 超长工具名缩短并能在响应里还原。
func TestBuildRequestToolPairing(t *testing.T) {
	long := "mcp__some_server__" + strings.Repeat("very_long_tool_name_", 4)
	out, b := build(t, `{
		"model": "claude-sonnet-5-5",
		"tools": [{"name":"`+long+`","description":"x","input_schema":{"type":"object"}}],
		"messages": [
			{"role":"user","content":"go"},
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"cmd":"ls"}},{"type":"tool_use","id":"t2","name":"Bash","input":{"cmd":"pwd"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"t3","name":"`+long+`","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t9","content":"orphan"},{"type":"tool_result","tool_use_id":"t1","content":"dup"}]}
		]}`)
	s := b.Get("conversationState")
	hist := s.Get("history.2.userInputMessage.userInputMessageContext.toolResults").Array()
	if len(hist) != 2 || hist[1].Get("toolUseId").String() != "t2" || hist[1].Get("status").String() != "error" ||
		hist[1].Get("content.0.text").String() != interruptedToolResult {
		t.Fatalf("历史中段没结果的调用应补中断结果：%s", s.Get("history.2"))
	}
	cur := s.Get("currentMessage.userInputMessage.userInputMessageContext.toolResults").Array()
	if len(cur) != 1 || cur[0].Get("toolUseId").String() != "t3" || cur[0].Get("isError").Bool() != true {
		t.Fatalf("当前消息：孤立和重复的结果去掉，最后一轮没结果的调用补中断结果：%s", s.Get("currentMessage"))
	}
	short := s.Get("history.3.assistantResponseMessage.toolUses.0.name").String()
	if len(short) > toolNameMax || out.toolNames[short] != long {
		t.Fatalf("超长工具名缩短：%q %v", short, out.toolNames)
	}
	names := []string{}
	for _, tl := range s.Get("currentMessage.userInputMessage.userInputMessageContext.tools").Array() {
		names = append(names, tl.Get("toolSpecification.name").String()+"|"+tl.Get("toolSpecification.description").String())
	}
	if len(names) != 2 || names[0] != short+"|x" || names[1] != "Bash|"+placeholderToolDescription {
		t.Fatalf("工具定义（声明的 + 历史里用过的占位）：%v", names)
	}
}

// 末尾是 assistant 时丢掉（续写）；末尾连续的 user 合并成一条当前消息；role=system 的消息变成 system-reminder；
// 图片：base64 进 images，url 留占位说明；文档留占位说明。
func TestBuildRequestMessageShapes(t *testing.T) {
	_, b := build(t, `{
		"model": "claude-sonnet-5-5",
		"messages": [
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]},
			{"role":"assistant","content":"seen"},
			{"role":"user","content":"part one"},
			{"role":"system","content":"remember the rules"},
			{"role":"user","content":[{"type":"document","title":"spec","source":{"type":"base64","media_type":"application/pdf","data":"JVBER"}}]},
			{"role":"assistant","content":"prefill"}
		]}`)
	s := b.Get("conversationState")
	if s.Get("history.0.userInputMessage.images.0.format").String() != "png" ||
		!strings.Contains(s.Get("history.0.userInputMessage.content").String(), "[image omitted: only base64 images are supported]") {
		t.Fatalf("图片：%s", s.Get("history.0"))
	}
	cur := s.Get("currentMessage.userInputMessage.content").String()
	want := "part one\n<system-reminder>\nremember the rules\n</system-reminder>\n[document \"spec\" omitted: documents are not supported by this gateway]"
	if cur != want {
		t.Fatalf("当前消息：%q", cur)
	}
	if len(s.Get("history").Array()) != 2 {
		t.Fatalf("续写的 assistant 应丢掉：%s", s.Get("history"))
	}
}

// 思考强度：只对支持的模型、要了思考时带；Claude 用 output_config，GPT 和 Grok 用 reasoning；disabled 不带（GPT 同时给了
// effort=none 时带 none）；
// Opus 4.6 只在 adaptive 下带。历史里的思考按模型回放：新模型都回放，旧模型只回放当前回合。
func TestBuildRequestThinking(t *testing.T) {
	cases := []struct {
		model, thinking, outputConfig, path, want string
	}{
		{"claude-sonnet-5-5", `{"type":"enabled","budget_tokens":10000}`, "", "additionalModelRequestFields.output_config.effort", "medium"},
		{"claude-sonnet-5-5", `{"type":"adaptive"}`, "", "additionalModelRequestFields.output_config.effort", "high"},
		{"claude-sonnet-5-5", `{"type":"adaptive"}`, `{"effort":"xhigh"}`, "additionalModelRequestFields.output_config.effort", "xhigh"},
		{"gpt-5.6-sol", `{"type":"enabled","budget_tokens":2000}`, "", "additionalModelRequestFields.reasoning.effort", "low"},
		{"claude-sonnet-5-5", `{"type":"disabled"}`, `{"effort":"high"}`, "additionalModelRequestFields", ""},
		{"claude-sonnet-5-5", `{"type":"disabled"}`, `{"effort":"none"}`, "additionalModelRequestFields", ""},
		{"gpt-5.6-sol", `{"type":"disabled"}`, `{"effort":"none"}`, "additionalModelRequestFields.reasoning.effort", "none"},
		{"gpt-5.6-sol", `{"type":"disabled"}`, `{"effort":"high"}`, "additionalModelRequestFields", ""},
		{"claude-sonnet-4-5", `{"type":"enabled","budget_tokens":10000}`, "", "additionalModelRequestFields", ""},
		{"claude-opus-4-6", `{"type":"enabled","budget_tokens":10000}`, "", "additionalModelRequestFields", ""},
		{"claude-opus-4-6", `{"type":"adaptive"}`, "", "additionalModelRequestFields.output_config.effort", "high"},
		{"claude-sonnet-5-5", `null`, "", "additionalModelRequestFields", ""},
	}
	for _, c := range cases {
		body := `{"model":"` + c.model + `","thinking":` + c.thinking + `,"messages":[{"role":"user","content":"x"}]`
		if c.outputConfig != "" {
			body += `,"output_config":` + c.outputConfig
		}
		_, b := build(t, body+"}")
		if got := b.Get(c.path).String(); got != c.want {
			t.Errorf("%s %s %s：%s = %q；想要 %q", c.model, c.thinking, c.outputConfig, c.path, got, c.want)
		}
	}

	msgs := `[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"t1","signature":"s1"},{"type":"text","text":"a1"}]},
		{"role":"user","content":"q2"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"t2","signature":"s2"},{"type":"tool_use","id":"u1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"u1","content":"done"}]}
	]`
	_, b := build(t, `{"model":"claude-sonnet-4-5","thinking":{"type":"enabled","budget_tokens":5000},"messages":`+msgs+`}`)
	h := b.Get("conversationState.history").Array()
	if h[1].Get("assistantResponseMessage.reasoningContent").Exists() || h[1].Get("assistantResponseMessage.content").String() != "a1" {
		t.Fatalf("旧模型不回放已结束回合的思考：%s", h[1])
	}
	if h[3].Get("assistantResponseMessage.reasoningContent.reasoningText.signature").String() != "s2" ||
		h[3].Get("assistantResponseMessage.content").String() != " " {
		t.Fatalf("当前回合的思考回放，只有工具调用时正文是一个空格：%s", h[3])
	}
	_, b = build(t, `{"model":"claude-sonnet-5-5","messages":`+msgs+`}`)
	if b.Get("conversationState.history.1.assistantResponseMessage.reasoningContent.reasoningText.text").String() != "t1" {
		t.Fatalf("新模型回放全部思考：%s", b.Get("conversationState.history.1"))
	}
}

// 回给客户端的思考块带不带文字：写了 display 照它；没写时 Opus 4.7 及以后、Sonnet 5 及以后、Fable、Mythos 不带，
// 更早的模型和 Haiku 带；没要思考时不涉及。
func TestBuildRequestThinkingDisplay(t *testing.T) {
	cases := []struct {
		model, thinking string
		omit            bool
	}{
		{"claude-opus-5-5", `{"type":"adaptive"}`, true},
		{"claude-opus-4-7", `{"type":"adaptive"}`, true},
		{"claude-sonnet-5", `{"type":"enabled","budget_tokens":4000}`, true},
		{"claude-fable-5-2", `{"type":"adaptive"}`, true},
		{"claude-opus-4-6", `{"type":"adaptive"}`, false},
		{"claude-sonnet-4-6", `{"type":"adaptive"}`, false},
		{"claude-haiku-5-5", `{"type":"adaptive"}`, false},
		{"claude-opus-5-5", `{"type":"adaptive","display":"summarized"}`, false},
		{"claude-opus-4-6", `{"type":"adaptive","display":"omitted"}`, true},
		{"claude-opus-5-5", `{"type":"disabled"}`, false},
		{"claude-opus-5-5", `null`, false},
	}
	for _, c := range cases {
		r, _ := build(t, `{"model":"`+c.model+`","thinking":`+c.thinking+`,"messages":[{"role":"user","content":"x"}]}`)
		if r.OmitsThinking() != c.omit {
			t.Errorf("%s %s：不带思考文字 = %v；想要 %v", c.model, c.thinking, r.OmitsThinking(), c.omit)
		}
	}
	r, _ := build(t, `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"x"}]}`)
	if r.ShowThinking(); r.OmitsThinking() {
		t.Fatal("ShowThinking 后应带思考文字")
	}
}

// 客户端回传"空文字 + 签名"的思考块：按签名补回文字后照常回放给上游；查不到的不回放，带文字的不动。
func TestRestoreThinking(t *testing.T) {
	body := `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"messages":[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s1"},{"type":"tool_use","id":"u1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"u1","content":"done"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"gone"},{"type":"tool_use","id":"u2","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"u2","content":"done"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"kept","signature":"s3"},{"type":"tool_use","id":"u3","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"u3","content":"done"}]}
	]}`
	req, err := ParseMessagesRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]string{"s1": "thought one", "s3": "other"}
	n, missed := RestoreThinking(req, func(sig string) (string, bool) { t, ok := stored[sig]; return t, ok })
	if n != 1 || missed != 1 {
		t.Fatalf("应补回 1 块、找不到 1 块，实际 %d、%d", n, missed)
	}
	out, err := BuildRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := out.MarshalBody()
	h := gjson.GetBytes(raw, "conversationState.history").Array()
	if h[1].Get("assistantResponseMessage.reasoningContent.reasoningText.text").String() != "thought one" ||
		h[1].Get("assistantResponseMessage.reasoningContent.reasoningText.signature").String() != "s1" {
		t.Fatalf("补回的思考应回放：%s", h[1])
	}
	if h[3].Get("assistantResponseMessage.reasoningContent").Exists() {
		t.Fatalf("查不到的不回放：%s", h[3])
	}
	if h[5].Get("assistantResponseMessage.reasoningContent.reasoningText.text").String() != "kept" {
		t.Fatalf("带文字的不动：%s", h[5])
	}
}

// 会话 ID：Claude Code 的 metadata.user_id（旧的字符串形态和新的 JSON 形态），没有时按内容派生、每轮相同。
func TestConversationID(t *testing.T) {
	for userID, want := range map[string]string{
		"user_abc_account_def_session_0b4445e1-1111-2222-3333-444455556666": "0b4445e1-1111-2222-3333-444455556666",
		`{"device_id":"d","account_uuid":"a","session_id":"9f9f"}`:          "9f9f",
	} {
		raw, _ := json.Marshal(userID)
		out, _ := build(t, `{"model":"claude-sonnet-5-5","metadata":{"user_id":`+string(raw)+`},"messages":[{"role":"user","content":"x"}]}`)
		if out.ConversationID != want {
			t.Errorf("user_id %q → %q；想要 %q", userID, out.ConversationID, want)
		}
	}
	a, _ := build(t, `{"model":"m","system":"s","messages":[{"role":"user","content":"first"}]}`)
	b, _ := build(t, `{"model":"m","system":"s","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"r"},{"role":"user","content":"second"}]}`)
	c, _ := build(t, `{"model":"m","system":"s","messages":[{"role":"user","content":"other"}]}`)
	if a.ConversationID != b.ConversationID || a.ConversationID == c.ConversationID || len(a.ConversationID) != 36 {
		t.Fatalf("派生的会话 ID：%q %q %q", a.ConversationID, b.ConversationID, c.ConversationID)
	}
}

// 请求本身有问题时返回 InvalidRequestError。
func TestBuildRequestInvalid(t *testing.T) {
	for _, body := range []string{
		`{"model":"","messages":[{"role":"user","content":"x"}]}`,
		`{"model":"m","messages":[]}`,
		`{"model":"m","messages":[{"role":"assistant","content":"x"}]}`,
	} {
		req, err := ParseMessagesRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		var ie *InvalidRequestError
		if _, err := BuildRequest(req); !errors.As(err, &ie) {
			t.Errorf("%s：应返回 InvalidRequestError，实际 %v", body, err)
		}
	}
}
