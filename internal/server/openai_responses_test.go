package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// 非流式：回最终的响应对象（上游给什么回什么）；用量记 openai_responses 接口，会话按 prompt_cache_key 认；
// 请求体原样交给适配，模型换成别名解析后的。
func TestResponsesNonStream(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-aliases", nil, `{"use_presets":true,"rules":"my-model => mock-standard"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("save aliases: %d %s", resp.StatusCode, readBody(resp))
	}

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h,
		`{"model":"my-model","prompt_cache_key":"sess-1","instructions":"be brief","input":[{"role":"user","content":[{"type":"input_text","text":"hello there"}]}]}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var r struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		Status string `json:"status"`
		Model  string `json:"model"`
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	decode(t, resp, &r)
	if !strings.HasPrefix(r.ID, "resp_") || r.Object != "response" || r.Status != "completed" || r.Model != "mock-standard" || len(r.Output) != 1 {
		t.Fatalf("response = %+v", r)
	}
	if o := r.Output[0]; o.Type != "message" || o.Role != "assistant" || len(o.Content) != 1 ||
		o.Content[0].Type != "output_text" || o.Content[0].Text != "Hello from tok_test (mock-standard)." {
		t.Fatalf("output = %+v", o)
	}
	if u := r.Usage; u.InputTokens != 30 || u.OutputTokens != 7 || u.TotalTokens != 37 {
		t.Fatalf("usage = %+v", u)
	}
	if sent := up.LastBody(testToken); sent["model"] != "mock-standard" || sent["instructions"] != "be brief" || sent["prompt_cache_key"] != "sess-1" {
		t.Fatalf("sent body = %v", sent)
	}

	rec := waitUsage(t, st, 1)[0]
	var detail store.UsageDetail
	_ = json.Unmarshal(rec.Detail, &detail)
	if rec.Protocol != store.ProtocolOpenAIResponses || rec.RequestModel != "my-model" || rec.ResolvedModel != "mock-standard" ||
		detail.Affinity == nil || detail.Affinity.Source != store.SessionPromptCacheKey {
		t.Fatalf("usage record = %+v, affinity = %+v", rec, detail.Affinity)
	}
}

// 入站一次读出顶层字段：只认顶层（input 里同名的不算），同名的取第一个，没有的为零值。
func TestTopLevel(t *testing.T) {
	in := gjson.Parse(`{"input":[{"model":"inner","stream":true}],"model":"a","reasoning":{"effort":"high"},"model":"b","x":1}`)
	f := topLevel(in, responsesFields)
	if f["model"].String() != "a" || f["stream"].Exists() || f["reasoning"].Get("effort").String() != "high" ||
		f["service_tier"].Exists() || len(f) != 2 {
		t.Fatalf("顶层字段不对：%v", f)
	}
}

// 推理强度换档只改 effort 这个值：空白、转义照样找得到，请求体其他部分逐字节不变；不是字符串、没换档时原样返回。
func TestReplaceEffort(t *testing.T) {
	cases := []struct{ body, to, want, wantEffort string }{
		{`{"input":[{"effort":"x"}],"reasoning" : { "effort" : "none" , "summary":"auto"}}`, "low",
			`{"input":[{"effort":"x"}],"reasoning" : { "effort" : "low" , "summary":"auto"}}`, "low"},
		{`{"reasoning":{"effort":"\u006eone"}}`, "low", `{"reasoning":{"effort":"low"}}`, "low"},
		{`{"reasoning":{"effort":1}}`, "low", `{"reasoning":{"effort":1}}`, "1"},
		{`{"reasoning":{"effort":"high"}}`, "high", `{"reasoning":{"effort":"high"}}`, "high"},
		{`{"reasoning":{}}`, "low", `{"reasoning":{}}`, ""},
	}
	for _, c := range cases {
		f := topLevel(gjson.Parse(c.body), responsesFields)
		out, effort := replaceEffort([]byte(c.body), f["reasoning"].Get("effort"), c.to)
		if string(out) != c.want || effort != c.wantEffort {
			t.Errorf("%s → %s %q", c.body, out, effort)
		}
	}
}

// 模型不支持的推理强度按模型目录换成最近的一档（mock-standard 是 low、medium、high），发给上游和记进用量的都是换后的；
// 支持的、不认得的档位原样交给上游。WebSocket 入站一样。
func TestResponsesEffortFollowsModelLevels(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	for i, c := range []struct{ effort, want string }{{"none", "low"}, {"xhigh", "high"}, {"medium", "medium"}, {"ultra", "ultra"}} {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", h,
			`{"model":"mock-standard","input":"hi","reasoning":{"effort":"`+c.effort+`"}}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.effort, resp.StatusCode, readBody(resp))
		}
		_ = readBody(resp)
		if sent := up.LastBody(testToken); sent["reasoning"].(map[string]any)["effort"] != c.want {
			t.Fatalf("%s: sent body = %v", c.effort, sent)
		}
		if rec := waitUsage(t, st, i+1)[0]; rec.Reasoning != c.want {
			t.Fatalf("%s: usage record = %+v", c.effort, rec)
		}
	}

	c := dialResponsesWS(t, srv, h)
	completedID(t, wsTurn(t, c, `{"type":"response.create","model":"mock-standard","input":"hi","reasoning":{"effort":"none"}}`))
	if sent := up.LastBody(testToken); sent["reasoning"].(map[string]any)["effort"] != "low" {
		t.Fatalf("websocket: sent body = %v", sent)
	}
}

// 流式：上游的事件原样转发（event 行加 data 行），最后是带完整输出的 response.completed；推理强度记进用量。
func TestResponsesStream(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-max","stream":true,"input":"stream me",
		"reasoning":{"effort":"high","summary":"auto"},"service_tier":" Priority "}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), readBody(resp))
	}
	var types []string
	var text, summary strings.Builder
	var final struct {
		Status string           `json:"status"`
		Output []map[string]any `json:"output"`
		Usage  struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	for _, block := range strings.Split(strings.TrimSpace(readBody(resp)), "\n\n") {
		name, data, _ := strings.Cut(block, "\n")
		var e struct {
			Type     string          `json:"type"`
			Delta    string          `json:"delta"`
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &e); err != nil || name != "event: "+e.Type {
			t.Fatalf("block %q: %v", block, err)
		}
		if typ := strings.TrimPrefix(e.Type, "response."); len(types) == 0 || types[len(types)-1] != typ {
			types = append(types, typ) // 连续的增量算一个（分几块到由上游决定）
		}
		switch e.Type {
		case "response.output_text.delta":
			text.WriteString(e.Delta)
		case "response.reasoning_summary_text.delta":
			summary.WriteString(e.Delta)
		case "response.completed":
			if err := json.Unmarshal(e.Response, &final); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := strings.Join(types, ","); got != "created,reasoning_summary_text.delta,output_text.delta,completed" {
		t.Fatalf("events = %s", got)
	}
	if text.String() != "Hello from tok_test (mock-max)." || summary.String() != "Let me think." || final.Status != "completed" ||
		len(final.Output) != 1 || final.Usage.InputTokens != 30 {
		t.Fatalf("text %q summary %q final %+v", text.String(), summary.String(), final)
	}
	rec := waitUsage(t, st, 1)[0]
	if !rec.Stream || rec.Reasoning != "high" || rec.ServiceTier != "priority" || rec.FirstTokenMs == nil {
		t.Fatalf("usage record = %+v", rec)
	}
}

// 客户端的请求头交给适配（去掉下游的鉴权头和 Cookie），适配挑出的上游响应头（假上游的会话状态）回给 Responses
// 客户端，流式和非流式都带；Chat 入站不带。
func TestResponsesSessionHeaders(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	h[mockupstream.SessionStateHeader] = "from-client"

	for _, stream := range []bool{false, true} {
		body := `{"model":"mock-standard","input":"hi","stream":` + map[bool]string{false: "false", true: "true"}[stream] + `}`
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, body)
		_ = readBody(resp)
		if resp.StatusCode != http.StatusOK || resp.Header.Get(mockupstream.SessionStateHeader) != "state-"+testToken {
			t.Fatalf("stream=%v: status %d, session state %q", stream, resp.StatusCode, resp.Header.Get(mockupstream.SessionStateHeader))
		}
		if got := up.LastHeader(testToken).Get(mockupstream.SessionStateHeader); got != "from-client" {
			t.Fatalf("stream=%v: forwarded session state = %q", stream, got)
		}
	}

	resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h, `{"model":"mock-standard","messages":[{"role":"user","content":"hi"}]}`)
	_ = readBody(resp)
	if resp.StatusCode != http.StatusOK || resp.Header.Get(mockupstream.SessionStateHeader) != "" {
		t.Fatalf("chat: status %d, session state %q", resp.StatusCode, resp.Header.Get(mockupstream.SessionStateHeader))
	}
}

func TestClientHeader(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for _, k := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie"} {
		r.Header.Set(k, "secret")
	}
	r.Header.Set("Session-Id", "s1")
	h := clientHeader(r)
	if len(h) != 1 || h.Get("Session-Id") != "s1" {
		t.Fatalf("client header = %v", h)
	}
	if r.Header.Get("Authorization") != "secret" {
		t.Fatal("clientHeader modified the request")
	}
}

// 错误用 OpenAI 的格式：未鉴权、请求体不是对象、缺模型、Key 不允许的模型、模型不存在。
func TestResponsesErrors(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"max","allowed_models":["mock-max*"]}`)}

	cases := []struct {
		headers map[string]string
		body    string
		status  int
		typ     string
		msg     string
	}{
		{nil, `{"model":"mock-standard","input":"x"}`, http.StatusUnauthorized, "authentication_error", ""},
		{h, `["mock-standard"]`, http.StatusBadRequest, "invalid_request_error", "JSON object"},
		{h, `{"input":"x"}`, http.StatusBadRequest, "invalid_request_error", "model"},
		{limited, `{"model":"mock-standard","input":"x"}`, http.StatusForbidden, "permission_error", "not allowed"},
		{h, `{"model":"mock-gone","input":"x"}`, http.StatusNotFound, "not_found_error", "mock-gone"},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", tc.headers, tc.body)
		var e struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if resp.StatusCode != tc.status || e.Error.Type != tc.typ || e.Error.Message == "" || !strings.Contains(e.Error.Message, tc.msg) {
			t.Errorf("%s: status %d error %+v, want %d %s %q", tc.body, resp.StatusCode, e.Error, tc.status, tc.typ, tc.msg)
		}
	}
}

// 通用层把对话标识、WebSocket 开关、建连等待和模型的原样对象交给适配：同一个会话标识得到同一个值、不带原值，没有会话标识时
// 按对话开头的内容算（开头相同的得到同一个值），没有带文字的用户消息时为空；
// 建连等待跟着调度设置；调度设置关掉 WebSocket 后不再允许。
func TestUpstreamConversation(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	send := func(body string) http.Header {
		t.Helper()
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, body)
		_ = readBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return up.LastHeader(testToken)
	}
	a := send(`{"model":"mock-standard","input":"hi","prompt_cache_key":"conv-1"}`)
	conv := a.Get(mockupstream.ConversationHeader)
	if conv == "" || strings.Contains(conv, "conv-1") || a.Get(mockupstream.WebSocketHeader) != "1" || a.Get(mockupstream.WebSocketWaitHeader) != "2000" ||
		a.Get(mockupstream.WebSocketIdleHeader) != "16" ||
		a.Get(mockupstream.NativeHeader) != "mock-standard" {
		t.Fatalf("first: %v", a)
	}
	if b := send(`{"model":"mock-standard","input":"again","prompt_cache_key":"conv-1"}`); b.Get(mockupstream.ConversationHeader) != conv {
		t.Fatalf("same session: %q vs %q", b.Get(mockupstream.ConversationHeader), conv)
	}
	if c := send(`{"model":"mock-standard","input":"hi","prompt_cache_key":"conv-2"}`); c.Get(mockupstream.ConversationHeader) == conv {
		t.Fatal("different sessions share a conversation")
	}
	d := send(`{"model":"mock-standard","input":"hi"}`).Get(mockupstream.ConversationHeader)
	if d == "" || d == conv {
		t.Fatalf("no session should use the content conversation: %q", d)
	}
	next := `{"model":"mock-standard","input":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`
	if e := send(next).Get(mockupstream.ConversationHeader); e != d {
		t.Fatalf("later turn by content: %q vs %q", e, d)
	}
	if f := send(`{"model":"mock-standard","input":[{"role":"developer","content":"x"}]}`); f.Get(mockupstream.ConversationHeader) != "" {
		t.Fatalf("no user text: %v", f)
	}

	var sched struct {
		Settings struct {
			UpstreamWebSocket       bool `json:"upstream_websocket"`
			UpstreamWebSocketWaitMs int  `json:"upstream_websocket_wait_ms"`
			UpstreamWebSocketIdle   int  `json:"upstream_websocket_idle"`
		} `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &sched)
	if !sched.Settings.UpstreamWebSocket || sched.Settings.UpstreamWebSocketWaitMs != 2000 || sched.Settings.UpstreamWebSocketIdle != 16 {
		t.Fatalf("upstream websocket should default to on with a 2s wait and 16 idle connections: %+v", sched.Settings)
	}
	for _, body := range []string{`{"upstream_websocket_idle":0}`, `{"upstream_websocket_idle":65}`} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("idle out of range %s: %d %s", body, resp.StatusCode, readBody(resp))
		}
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"upstream_websocket_wait_ms":15001}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wait over 15s: %d %s", resp.StatusCode, readBody(resp))
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"upstream_websocket_wait_ms":0,"upstream_websocket_idle":4}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("update wait: %d %s", resp.StatusCode, readBody(resp))
	}
	if z := send(`{"model":"mock-standard","input":"hi","prompt_cache_key":"conv-1"}`); z.Get(mockupstream.WebSocketWaitHeader) != "0" || z.Get(mockupstream.WebSocketIdleHeader) != "4" {
		t.Fatalf("wait 0: %v", z)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"upstream_websocket":false}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("update: %d %s", resp.StatusCode, readBody(resp))
	}
	if e := send(`{"model":"mock-standard","input":"hi","prompt_cache_key":"conv-1"}`); e.Get(mockupstream.WebSocketHeader) != "" || e.Get(mockupstream.ConversationHeader) != conv {
		t.Fatalf("websocket off: %v", e)
	}
}

// 去掉工作区 Git 信息（默认关）、清理失效的推理条目（默认开）：按调度设置交给适配。
func TestAdapterSwitchSettings(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	send := func() http.Header {
		t.Helper()
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"mock-standard","input":"hi"}`)
		_ = readBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return up.LastHeader(testToken)
	}
	var sched struct {
		Settings schedulingView `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &sched)
	if got := send(); sched.Settings.StripWorkspaceGit || got.Get(mockupstream.StripWorkspaceGitHeader) != "" ||
		!sched.Settings.RepairReasoning || got.Get(mockupstream.RepairReasoningHeader) != "1" {
		t.Fatalf("去掉 Git 信息默认应关、清理推理条目默认应开：%+v %v", sched.Settings, got)
	}
	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"strip_workspace_git":true,"repair_reasoning":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存失败：%d %s", resp.StatusCode, readBody(resp))
	}
	resp.Body.Close()
	if got := send(); got.Get(mockupstream.StripWorkspaceGitHeader) != "1" || got.Get(mockupstream.RepairReasoningHeader) != "" {
		t.Fatalf("改了设置后应按新的交给适配：%v", got)
	}
}
