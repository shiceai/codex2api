package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// anthropicHeaders 导入账号、建 Key，返回 Claude Code 的请求头写法（x-api-key 加 anthropic-version）。
func anthropicHeaders(t *testing.T, srv *httptest.Server) map[string]string {
	h := importAndKey(t, srv)
	return map[string]string{"x-api-key": h["x-api-key"], "anthropic-version": "2023-06-01"}
}

func TestMessagesNonStream(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h,
		`{"model":"claude-sonnet-4-5","max_tokens":100,"system":"be brief","messages":[{"role":"user","content":"hello there"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var msg struct {
		Type       string `json:"type"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	decode(t, resp, &msg)
	if msg.Type != "message" || msg.Model != "claude-sonnet-4-5" || msg.StopReason != "end_turn" {
		t.Fatalf("message = %+v", msg)
	}
	if len(msg.Content) != 1 || msg.Content[0].Type != "text" || msg.Content[0].Text != "Hello from "+testKiroKey+" (claude-sonnet-4.5)." {
		t.Fatalf("content = %+v", msg.Content)
	}
	if msg.Usage.InputTokens <= 0 || msg.Usage.OutputTokens <= 0 {
		t.Fatalf("usage = %+v", msg.Usage)
	}
}

func TestMessagesStream(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h,
		`{"model":"claude-sonnet-4.5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"stream me"}]}]}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), readBody(resp))
	}
	body := readBody(resp)
	var names []string
	var text strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			names = append(names, name)
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var ev struct {
				Delta struct {
					Text string `json:"text"`
				} `json:"delta"`
			}
			_ = json.Unmarshal([]byte(data), &ev)
			text.WriteString(ev.Delta.Text)
		}
	}
	want := "message_start content_block_start content_block_delta content_block_delta content_block_stop message_delta message_stop"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("events = %s\nbody:\n%s", got, body)
	}
	if text.String() != "Hello from "+testKiroKey+" (claude-sonnet-4.5)." {
		t.Fatalf("text = %q", text.String())
	}
}

func TestMessagesCountTokensAndModels(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/messages/count_tokens", h,
		`{"model":"claude-sonnet-4.5","messages":[{"role":"user","content":"one two three four five six seven eight"}]}`)
	var counted struct {
		InputTokens int `json:"input_tokens"`
	}
	decode(t, resp, &counted)
	if counted.InputTokens <= 0 {
		t.Fatalf("input_tokens = %d", counted.InputTokens)
	}

	var list struct {
		Data []struct {
			Type        string `json:"type"`
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
		HasMore bool `json:"has_more"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/v1/models", h, ""), &list)
	if len(list.Data) != 4 || list.Data[0].ID != "claude-haiku-4-5" || list.Data[0].Type != "model" || list.HasMore {
		t.Fatalf("models = %+v", list)
	}
	var one struct {
		ID string `json:"id"`
	}
	// 两种写法都能查，返回的 id 和列表里一致（官方写法）。
	for _, name := range []string{"claude-opus-5-5", "claude-opus-5.5"} {
		decode(t, doReq(t, srv, http.MethodGet, "/v1/models/"+name, h, ""), &one)
		if one.ID != "claude-opus-5-5" {
			t.Fatalf("%s: model = %+v", name, one)
		}
	}
}

// 错误都是 Messages 的格式：没带 Key 401、请求不合法 400、模型不存在 404。
func TestMessagesErrors(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)
	check := func(resp *http.Response, status int, errType string) {
		t.Helper()
		var body struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		decode(t, resp, &body)
		if resp.StatusCode != status || body.Type != "error" || body.Error.Type != errType || body.Error.Message == "" {
			t.Fatalf("status %d body %+v，应为 %d %s", resp.StatusCode, body, status, errType)
		}
	}
	msg := `{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":"x"}]}`
	check(doReq(t, srv, http.MethodPost, "/v1/messages", nil, msg), http.StatusUnauthorized, "authentication_error")
	check(doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"claude-sonnet-4.5","messages":[]}`),
		http.StatusBadRequest, "invalid_request_error")
	check(doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"messages":[{"role":"user","content":"x"}]}`),
		http.StatusBadRequest, "invalid_request_error")
	check(doReq(t, srv, http.MethodPost, "/v1/messages", h, strings.Replace(msg, "claude-sonnet-4.5", "no-such-model", 1)),
		http.StatusNotFound, "not_found_error")
}

// 别名：自定义规则把目录里没有的名字映射到号池里的模型；响应和用量记客户端原名，用量记实际发出的模型。
func TestMessagesModelAlias(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := anthropicHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-aliases", nil,
		`{"use_presets":true,"rules":"# 旧 Haiku 用 Sonnet\nclaude-3*haiku* => claude-sonnet-4.5"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save aliases: %d %s", resp.StatusCode, readBody(resp))
	}
	resp = doReq(t, srv, http.MethodPost, "/v1/messages", h,
		`{"model":"claude-3-5-haiku-20241022","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("aliased request: %d %s", resp.StatusCode, readBody(resp))
	}
	var msg struct {
		Model string `json:"model"`
	}
	decode(t, resp, &msg)
	if msg.Model != "claude-3-5-haiku-20241022" {
		t.Fatalf("响应里的 model 应原样回传：%q", msg.Model)
	}

	var test struct {
		Target   string     `json:"target"`
		Rule     *aliasRule `json:"rule"`
		Resolved string     `json:"resolved"`
	}
	decode(t, doReq(t, srv, http.MethodPost, "/api/admin/settings/model-aliases/test", nil, `{"model":"Claude-3-5-Haiku[1m]"}`), &test)
	if test.Target != "claude-sonnet-4.5" || test.Rule == nil || test.Rule.Pattern != "claude-3*haiku*" || test.Resolved != "claude-sonnet-4.5" {
		t.Fatalf("test = %+v", test)
	}

	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-aliases", nil, `{"rules":"oops"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("格式不对的规则应返回 400，实际 %d", resp.StatusCode)
	}

	svc.Close(t.Context()) // 写完排队的用量记录
	var logs struct {
		Records []struct {
			RequestModel  string `json:"request_model"`
			ResolvedModel string `json:"resolved_model"`
			Protocol      string `json:"protocol"`
		} `json:"records"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?protocol=anthropic", nil, ""), &logs)
	if len(logs.Records) != 1 || logs.Records[0].RequestModel != "claude-3-5-haiku-20241022" ||
		logs.Records[0].ResolvedModel != "claude-sonnet-4.5" || logs.Records[0].Protocol != "anthropic" {
		t.Fatalf("usage = %+v", logs.Records)
	}
	// 用量页的其它接口选项能筛，只是没有记录；不认识的接口 400。
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?protocol=openai", nil, ""), &logs)
	if len(logs.Records) != 0 {
		t.Fatalf("openai 应筛不出记录：%+v", logs.Records)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?protocol=foo", nil, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("不认识的接口应 400：%d", resp.StatusCode)
	}
}
