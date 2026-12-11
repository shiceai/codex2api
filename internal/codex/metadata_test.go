package codex

import (
	"encoding/json"
	"net/http"
	"testing"
)

// response.metadata 的 headers 去掉凭据、账号身份、逐跳头（含 Connection 点名的）和目录版本标记，其余头和字段保留；
// 别的事件、没有 headers、没有要去掉的头时原样交出（返回 nil）。
func TestStripMetadataHeaders(t *testing.T) {
	data := `{"type":"response.metadata","response_id":"resp_1","metadata":{"type":"safety_buffering","note":"<a&b>"},` +
		`"headers":{"x-codex-turn-state":"state-1","Chatgpt-Account-Id":"acct-1","set-cookie":["a=b"],` +
		`"connection":"keep-alive, X-Hop","x-hop":"1","x-request-id":"req-1","x-models-etag":"W/\"e\""}}`
	got := stripMetadataHeaders("response.metadata", []byte(data))
	var ev struct {
		Type     string            `json:"type"`
		Metadata map[string]string `json:"metadata"`
		Headers  map[string]any    `json:"headers"`
	}
	if err := json.Unmarshal(got, &ev); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	if ev.Type != "response.metadata" || ev.Metadata["note"] != "<a&b>" || len(ev.Headers) != 2 ||
		ev.Headers["x-codex-turn-state"] != "state-1" || ev.Headers["x-request-id"] != "req-1" {
		t.Fatalf("改写不对：%s", got)
	}

	for name, c := range map[string]struct{ typ, data string }{
		"别的事件":        {"response.output_text.delta", `{"type":"response.output_text.delta","headers":{"cookie":"x"}}`},
		"没有 headers":  {"response.metadata", `{"type":"response.metadata","metadata":{"type":"x"}}`},
		"headers 是数组": {"response.metadata", `{"type":"response.metadata","headers":[{"cookie":"x"}]}`},
		"没有要去掉的":      {"codex.response.metadata", `{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"s"}}`},
	} {
		if got := stripMetadataHeaders(c.typ, []byte(c.data)); got != nil {
			t.Errorf("%s 应原样交出：%s", name, got)
		}
	}
}

// response.metadata 只交给官方 Codex 客户端（带 Originator 头）：别的客户端拿走这个事件；codex.response.metadata 和别的
// 事件照旧。
func TestClientRewrite(t *testing.T) {
	meta := []byte(`{"type":"response.metadata","metadata":{"openai_chatgpt_moderation_metadata":{}}}`)
	turn := []byte(`{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"ts"}}`)
	codex := clientRewrite(http.Header{"Originator": {"codex_exec"}})
	if got := codex("response.metadata", meta); got != nil {
		t.Fatalf("官方 Codex 客户端应原样拿到：%q", got)
	}
	other := clientRewrite(http.Header{})
	if got := other("response.metadata", meta); got == nil || len(got) != 0 {
		t.Fatalf("别的客户端应拿走 response.metadata：%q", got)
	}
	if got := other("codex.response.metadata", turn); got != nil {
		t.Fatalf("codex.response.metadata 应照旧：%q", got)
	}
	if got := clientRewrite(nil)("response.output_text.delta", []byte(`{"delta":"x"}`)); got != nil {
		t.Fatalf("别的事件应原样：%q", got)
	}
}
