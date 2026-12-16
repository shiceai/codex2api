package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
)

// 一条用户消息的文字超过上限：三种入站转换后都在网关拦下、不发上游，按各自的错误格式回 400，OpenAI 格式带上和
// 上游拒绝超长输入时一样的错误代码。
func TestInputTooLarge(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	text, _ := json.Marshal(strings.Repeat("a", 1<<20+1))
	cases := []struct {
		path, body string
		anthropic  bool
	}{
		{"/v1/responses", `{"model":"mock-standard","input":` + string(text) + `}`, false},
		{"/v1/chat/completions", `{"model":"mock-standard","messages":[{"role":"user","content":` + string(text) + `}]}`, false},
		{"/v1/messages", `{"model":"mock-standard","max_tokens":10,"messages":[{"role":"user","content":` + string(text) + `}]}`, true},
	}
	for _, c := range cases {
		resp := doReq(t, srv, http.MethodPost, c.path, h, c.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status %d: %s", c.path, resp.StatusCode, readBody(resp))
		}
		var e struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if !strings.Contains(e.Error.Message, "exceeds the context window") {
			t.Fatalf("%s: %+v", c.path, e)
		}
		if c.anthropic {
			if e.Type != "error" || e.Error.Type != "invalid_request_error" {
				t.Fatalf("%s: %+v", c.path, e)
			}
		} else if e.Error.Code != "context_length_exceeded" || e.Error.Type != "invalid_request_error" {
			t.Fatalf("%s: %+v", c.path, e)
		}
	}
	if gen, _ := up.Calls(testToken); gen != 0 {
		t.Fatalf("oversized input reached upstream %d times", gen)
	}
}
