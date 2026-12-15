package server

import (
	"strings"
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

	// 第一条用户消息开头的 <system-reminder> 段不算（不分大小写，可以有几段，可以是单独的内容段）；只有提醒时照算。
	hello := contentKey([]byte(`{"input":"hello"}`))
	for _, b := range []string{
		`{"input":"<system-reminder>today is Monday</system-reminder>\nhello"}`,
		`{"input":" <SYSTEM-REMINDER>a</SYSTEM-REMINDER><system-reminder>b</system-reminder>hello"}`,
		`{"input":[{"role":"user","content":[{"type":"input_text","text":"<system-reminder>files: a.go</system-reminder>"},{"type":"input_text","text":"hello"}]}]}`,
	} {
		if contentKey([]byte(b)) != hello {
			t.Fatalf("reminder should be ignored: %s", b)
		}
	}
	r1 := contentKey([]byte(`{"input":"<system-reminder>a</system-reminder>"}`))
	r2 := contentKey([]byte(`{"input":"<system-reminder>b</system-reminder>"}`))
	if r1 == "" || r1 == r2 || contentKey([]byte(`{"input":"<system-reminder>a hello"}`)) == hello {
		t.Fatal("reminder-only or unclosed reminder should be kept")
	}

	// 提示词只取开头 contentHead 个字（按字符数，不按字节）。
	prompt := func(field, tail string) string {
		p := strings.Repeat("中", contentHead-1) + tail
		if field == "instructions" {
			return contentKey([]byte(`{"instructions":"` + p + `","input":"hello"}`))
		}
		return contentKey([]byte(`{"input":[{"role":"system","content":"` + p + `"},{"role":"user","content":"hello"}]}`))
	}
	for _, field := range []string{"instructions", "system"} {
		if prompt(field, "a") == prompt(field, "b") {
			t.Fatalf("%s: change within the head should change the key", field)
		}
		if prompt(field, "a time 1") != prompt(field, "a time 2") {
			t.Fatalf("%s: change after the head should not change the key", field)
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
