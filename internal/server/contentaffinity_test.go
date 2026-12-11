package server

import (
	"testing"

	"github.com/shiceai/codex2api/internal/relay"
)

// 内容指纹：同一个对话的后续轮次（多了助手回复、工具结果、后面的消息，换了工具）不变；instructions、第一条用户消息之前的
// system/developer 消息、第一条用户消息的文字变了就不同；没有带文字的用户消息时为空。字符串 input 当作第一条用户消息。
func TestContentKey(t *testing.T) {
	first := `{"instructions":"be brief","input":[{"type":"message","role":"developer","content":"env A"},
		{"role":"user","content":[{"type":"input_text","text":"hello"},{"type":"input_image","image_url":"data:x"}]}]}`
	base := contentKey([]byte(first))
	if base == "" {
		t.Fatal("empty key")
	}
	same := []string{
		`{"instructions":"be brief","tools":[{"type":"function","name":"f"}],"input":[{"role":"developer","content":[{"type":"input_text","text":"env A"}]},
			{"role":"user","content":[{"type":"input_text","text":"hello"}]},
			{"role":"assistant","content":[{"type":"output_text","text":"hi"}]},
			{"type":"function_call","name":"f","arguments":"{}"},
			{"role":"user","content":"next question"}]}`,
	}
	for _, b := range same {
		if k := contentKey([]byte(b)); k != base {
			t.Fatalf("later turn changed the key: %s", b)
		}
	}
	differ := []string{
		`{"instructions":"be verbose","input":[{"role":"developer","content":"env A"},{"role":"user","content":"hello"}]}`,
		`{"instructions":"be brief","input":[{"role":"developer","content":"env B"},{"role":"user","content":"hello"}]}`,
		`{"instructions":"be brief","input":[{"role":"user","content":"hello"}]}`,
		`{"instructions":"be brief","input":[{"role":"developer","content":"env A"},{"role":"user","content":"hello!"}]}`,
	}
	seen := map[string]bool{base: true}
	for _, b := range differ {
		k := contentKey([]byte(b))
		if k == "" || seen[k] {
			t.Fatalf("should be a distinct key: %s", b)
		}
		seen[k] = true
	}
	if contentKey([]byte(`{"input":"hello"}`)) != contentKey([]byte(`{"input":[{"role":"user","content":"hello"}]}`)) {
		t.Fatal("string input should equal one user message")
	}
	for _, b := range []string{`{"input":[]}`, `{"input":[{"role":"developer","content":"x"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:x"}]}]}`, `{}`} {
		if k := contentKey([]byte(b)); k != "" {
			t.Fatalf("%s: want empty, got %s", b, k)
		}
	}

	// 有会话标识时不算。
	req := relay.Request{Body: []byte(first), Session: "s1"}
	withContentAffinity(&req)
	if req.ContentKey != "" {
		t.Fatal("session present but content key set")
	}
	req.Session = ""
	withContentAffinity(&req)
	if req.ContentKey != base {
		t.Fatal("content key not set")
	}
}
