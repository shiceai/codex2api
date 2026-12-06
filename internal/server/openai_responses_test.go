package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/store"
)

// 非流式：回 Responses 的响应对象；用量记 openai_responses 接口，会话按 prompt_cache_key 认。
func TestResponsesNonStream(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h,
		`{"model":"claude-sonnet-4-5","prompt_cache_key":"sess-1","instructions":"be brief","input":[{"role":"user","content":[{"type":"input_text","text":"hello there"}]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
	}
	var r struct {
		ID           string `json:"id"`
		Object       string `json:"object"`
		Status       string `json:"status"`
		Model        string `json:"model"`
		Instructions string `json:"instructions"`
		Output       []struct {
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
	if !strings.HasPrefix(r.ID, "resp_") || r.Object != "response" || r.Status != "completed" || r.Model != "claude-sonnet-4-5" ||
		r.Instructions != "be brief" || len(r.Output) != 1 {
		t.Fatalf("response = %+v", r)
	}
	if o := r.Output[0]; o.Type != "message" || o.Role != "assistant" || len(o.Content) != 1 ||
		o.Content[0].Type != "output_text" || o.Content[0].Text != "Hello from ksk_test (claude-sonnet-4.5)." {
		t.Fatalf("output = %+v", o)
	}
	if u := r.Usage; u.InputTokens <= 0 || u.OutputTokens <= 0 || u.TotalTokens != u.InputTokens+u.OutputTokens {
		t.Fatalf("usage = %+v", u)
	}

	rec := waitUsage(t, st, 1)[0]
	var detail store.UsageDetail
	_ = json.Unmarshal(rec.Detail, &detail)
	if rec.Protocol != store.ProtocolOpenAIResponses || rec.RequestModel != "claude-sonnet-4-5" || rec.ResolvedModel != "claude-sonnet-4.5" ||
		detail.Affinity == nil || detail.Affinity.Source != store.SessionPromptCacheKey {
		t.Fatalf("usage record = %+v, affinity = %+v", rec, detail.Affinity)
	}
}

// 流式：event 行加 data 行；要了思考和签名时先出 reasoning 条目（摘要是思考文字，签名在 encrypted_content），
// 最后是带完整输出的 response.completed。
func TestResponsesStream(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", h, `{"model":"claude-opus-5-5","stream":true,"input":"stream me",
		"reasoning":{"effort":"high","summary":"auto"},"include":["reasoning.encrypted_content"]}`)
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
	want := "created,in_progress," +
		"output_item.added,reasoning_summary_part.added,reasoning_summary_text.delta,reasoning_summary_text.done,reasoning_summary_part.done,output_item.done," +
		"output_item.added,content_part.added,output_text.delta,output_text.done,content_part.done,output_item.done,completed"
	if got := strings.Join(types, ","); got != want {
		t.Fatalf("events = %s", got)
	}
	if text.String() != "Hello from ksk_test (claude-opus-5.5)." || summary.String() != "Let me think." || final.Status != "completed" ||
		len(final.Output) != 2 || final.Output[0]["encrypted_content"] != "mock-signature" || final.Usage.InputTokens <= 0 {
		t.Fatalf("text %q summary %q final %+v", text.String(), summary.String(), final)
	}
}

// 错误用 OpenAI 的格式：未鉴权、不支持的 previous_response_id、Key 不允许的模型、模型不存在。
func TestResponsesErrors(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := openaiHeaders(t, srv)
	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"opus","allowed_models":["claude-opus-*"]}`)}

	cases := []struct {
		headers map[string]string
		body    string
		status  int
		typ     string
		msg     string
	}{
		{nil, `{"model":"claude-sonnet-4-5","input":"x"}`, http.StatusUnauthorized, "authentication_error", ""},
		{h, `{"model":"claude-sonnet-4-5","input":"x","previous_response_id":"resp_1"}`, http.StatusBadRequest, "invalid_request_error", "previous_response_id"},
		{limited, `{"model":"claude-sonnet-4-5","input":"x"}`, http.StatusForbidden, "permission_error", "not allowed"},
		{h, `{"model":"claude-opus-9","input":"x"}`, http.StatusNotFound, "not_found_error", "claude-opus-9"},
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
