package codex

import (
	"encoding/json"
	"testing"
)

// response.metadata 的 headers 去掉凭据、账号身份和逐跳头（含 Connection 点名的），其余头和字段保留；
// 别的事件、没有 headers、没有要去掉的头时原样交出（返回 nil）。
func TestStripMetadataHeaders(t *testing.T) {
	data := `{"type":"response.metadata","response_id":"resp_1","metadata":{"type":"safety_buffering","note":"<a&b>"},` +
		`"headers":{"x-codex-turn-state":"state-1","Chatgpt-Account-Id":"acct-1","set-cookie":["a=b"],` +
		`"connection":"keep-alive, X-Hop","x-hop":"1","x-request-id":"req-1"}}`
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
