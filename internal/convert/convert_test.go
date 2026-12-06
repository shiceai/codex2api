package convert

import (
	"strings"
	"testing"
)

func TestNormalizeSchema(t *testing.T) {
	for in, want := range map[string]string{
		``:     `{"type":"object","properties":{}}`,
		`null`: `{"type":"object","properties":{}}`,
		`[1]`:  `{"type":"object","properties":{}}`,
		// 去掉方言声明和 \p{…} 的 pattern；属性名正好是关键字的不动，enum 里的数据不动。
		`{"$schema":"x","$id":"y","type":"object","properties":{"$id":{"type":"string","pattern":"\\p{L}+"},"n":{"enum":[{"$id":1}]}}}`: `{"properties":{"$id":{"type":"string"},"n":{"enum":[{"$id":1}]}},"type":"object"}`,
		// 没写类型的补 object 和 properties，数组和数字原样。
		`{"required":["a"],"properties":{"a":{"type":"array","items":{"$schema":"x","type":"number","maximum":1.50}}}}`: `{"properties":{"a":{"items":{"maximum":1.50,"type":"number"},"type":"array"}},"required":["a"],"type":"object"}`,
		`{"type":["object","null"]}`: `{"properties":{},"type":["object","null"]}`,
		`{"type":"string"}`:          `{"type":"string"}`,
	} {
		if got := string(NormalizeSchema([]byte(in))); got != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestShortID(t *testing.T) {
	if ShortID("call_1") != "call_1" {
		t.Fatal("short id changed")
	}
	long := strings.Repeat("x", 100)
	s := ShortID(long)
	if len(s) != 64 || s != ShortID(long) || s == ShortID(long+"y") {
		t.Fatalf("ShortID: %q", s)
	}
}
