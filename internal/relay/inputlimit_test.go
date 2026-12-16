package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/logx"
)

// 一条用户消息的文字超过适配给的上限（模拟上游同 Codex，1 << 20 字符）：不选号、不发上游，返回和上游拒绝超长输入时
// 一样的 400 和错误代码，记一条没有账号的用量（输入超长、请求摘要）；正好到上限、多字节字符按字符数、开发者消息和
// 工具结果超长、几条用户消息合起来超过都放行。
func TestInputLimit(t *testing.T) {
	e := newEnv(t, "a")
	const limit = 1 << 20
	msg := func(role, text string) map[string]any {
		return map[string]any{"role": role, "content": []map[string]any{{"type": "input_text", "text": text}}}
	}
	body := func(input any) []byte {
		raw, err := json.Marshal(map[string]any{"model": standard, "input": input})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	over := strings.Repeat("a", limit+1)

	rejected := map[string][]byte{
		"array":  body([]any{msg("developer", "be brief"), msg("user", "hi"), msg("assistant", "ok"), msg("user", over)}),
		"string": body(over),
		"plain":  body([]any{map[string]any{"role": "user", "content": over}}),
	}
	for name, b := range rejected {
		ctx := logx.WithRequestID(context.Background(), "rid-input-"+name)
		_, err := e.relay.Generate(ctx, Request{Body: b, Model: standard, APIKeyID: 3})
		var re *Error
		if !errors.As(err, &re) || re.Status != http.StatusBadRequest || re.UpstreamCode != "context_length_exceeded" ||
			re.Message != inputTooLargeMessage {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if gen, _ := e.up.Calls("a"); gen != 0 {
		t.Fatalf("rejected input reached upstream %d times", gen)
	}
	if e.relay.FailureSource(KindInputTooLarge) != SourceGateway || !CallerFailure(KindInputTooLarge) {
		t.Fatal("input_too_large should be a gateway, caller-side failure")
	}

	allowed := map[string][]byte{
		"at limit":  body([]any{msg("user", strings.Repeat("a", limit))}),
		"multibyte": body([]any{msg("user", strings.Repeat("中", limit))}),
		"developer": body([]any{msg("developer", over), msg("user", "hi")}),
		"tool":      body([]any{msg("user", "hi"), map[string]any{"type": "function_call_output", "call_id": "c1", "output": over}}),
		"two users": body([]any{msg("user", over[:limit/2+1]), msg("user", over[:limit/2+1])}),
		"image":     body([]any{map[string]any{"role": "user", "content": []map[string]any{{"type": "input_text", "text": "look"}, {"type": "input_image", "image_url": "data:image/png;base64," + over}}}}),
	}
	for name, b := range allowed {
		if status, _, _, err := e.generateReq(context.Background(), Request{Body: b, Model: standard}); err != nil || status != http.StatusOK {
			t.Fatalf("%s: %d %v", name, status, err)
		}
	}
	if gen, _ := e.up.Calls("a"); gen != len(allowed) {
		t.Fatalf("allowed requests reached upstream %d times, want %d", gen, len(allowed))
	}

	// usageByRequest 会关闭执行层，放在最后。
	rec, d := e.usageByRequest("rid-input-array")
	if rec.StatusCode != http.StatusBadRequest || rec.AccountID != 0 || rec.APIKeyID != 3 || d.Error == nil ||
		d.Error.Kind != KindInputTooLarge || !strings.Contains(d.Error.Message, "1048577") || d.Request == nil {
		t.Fatalf("record: %+v detail %+v request %+v", rec, d.Error, d.Request)
	}
}

// longestUserInput 只关心有没有超过上限：请求体不超过上限字节时不解析；找到超长的就停。
func TestLongestUserInput(t *testing.T) {
	if n := longestUserInput([]byte(`{"input":"hello"}`), 100); n != 0 {
		t.Fatalf("small body: %d", n)
	}
	b := []byte(`{"input":[{"role":"user","content":"` + strings.Repeat("é", 30) + `"},{"role":"user","content":[{"type":"input_text","text":"` +
		strings.Repeat("x", 12) + `"}]}]}`)
	if n := longestUserInput(b, 20); n != 30 {
		t.Fatalf("longest: %d", n)
	}
	if n := longestUserInput(b, 40); n > 40 {
		t.Fatalf("under limit: %d", n)
	}
}
