package codex

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// 环境信息的时区：只换整段由 environment_context 包住、恰好一个 timezone 的；别的文本、引用的示例、格式不认识的不动。
func TestRewriteTimezone(t *testing.T) {
	env := "<environment_context>\n  <cwd>/w</cwd>\n  <shell>bash</shell>\n  <current_date>2026-12-13</current_date>\n" +
		"  <timezone>Asia/Shanghai</timezone>\n</environment_context>"
	want := strings.Replace(env, "Asia/Shanghai", "America/New_York", 1)
	for _, c := range []struct {
		name, in, want string
		ok             bool
	}{
		{"环境信息", env, want, true},
		{"首尾空白", "\n" + env + "\n", "\n" + want + "\n", true},
		{"已经是目标时区", want, want, false},
		{"没有时区不补", "<environment_context>\n  <cwd>/w</cwd>\n</environment_context>", "", false},
		{"引用在别的文本里", "看这段：" + env, "", false},
		{"两个时区", strings.Replace(env, "</environment_context>", "<timezone>UTC</timezone></environment_context>", 1), "", false},
		{"时区里有元素", strings.Replace(env, "Asia/Shanghai", "<x>Asia</x>", 1), "", false},
		{"没有结束标签", strings.Replace(env, "</timezone>", "", 1), "", false},
		{"普通文本", "hi", "", false},
	} {
		got, ok := rewriteTimezone(c.in, "America/New_York")
		if c.want == "" {
			c.want = c.in
		}
		if got != c.want || ok != c.ok {
			t.Errorf("%s：得到 %q %v，应为 %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

// 改写请求体时：user 消息里的环境信息（数组和字符串两种 content、历史里的每一段）都换时区，别的角色和文本不动；
// tz 为空时不改。
func TestPrepareBodyTimezone(t *testing.T) {
	env := func(tz string) string {
		return "<environment_context>\n  <current_date>2026-12-13</current_date>\n  <timezone>" + tz + "</timezone>\n</environment_context>"
	}
	raw := `{"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":` + jsonString(env("Asia/Shanghai")) + `},{"type":"input_text","text":"hi"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":` + jsonString(env("Asia/Shanghai")) + `}]},
		{"type":"message","role":"user","content":` + jsonString(env("Asia/Shanghai")) + `},
		{"type":"message","role":"developer","content":[{"type":"input_text","text":` + jsonString(env("Asia/Shanghai")) + `}]}]}`
	out, err := preparedJSON([]byte(raw), nil, "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"input.0.content.0.text": env("America/New_York"),
		"input.0.content.1.text": "hi",
		"input.1.content.0.text": env("Asia/Shanghai"),
		"input.2.content":        env("America/New_York"),
		"input.3.content.0.text": env("Asia/Shanghai"),
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Errorf("%s = %q，应为 %q", path, got, want)
		}
	}
	out, err = preparedJSON([]byte(raw), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(out, "input.0.content.0.text").String(); got != env("Asia/Shanghai") {
		t.Errorf("tz 为空时不应改：%q", got)
	}
}

// preparedJSON 是 prepareBody 改写（模型 m、安装身份 inst）后编码成的请求体，同走 HTTP 时发出的。
func preparedJSON(raw []byte, native json.RawMessage, tz string) ([]byte, error) {
	body, err := prepareBody(raw, "m", "inst", native, tz, false)
	if err != nil {
		return nil, err
	}
	return marshalJSON(body)
}

// jsonString 把 s 写成 JSON 字符串字面量。
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
