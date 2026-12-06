package server

import (
	"strings"
	"testing"
)

func TestNormalizeModelName(t *testing.T) {
	for in, want := range map[string]string{
		"claude-sonnet-5-5":            "claude-sonnet-5-5",
		"claude-sonnet-5-5-20261015":   "claude-sonnet-5-5",
		"claude-opus-5-5[1m]":          "claude-opus-5-5",
		"Claude-Opus-5-5-20261015[1m]": "claude-opus-5-5",
		" grok-4.7 ":                   "grok-4.7",
		"20261015":                     "20261015", // 整个名字都是日期时不动
		"claude-3-5-haiku-20241022":    "claude-3-5-haiku",
		"gpt-5.6-terra":                "gpt-5.6-terra",
		"model-1234567":                "model-1234567", // 7 位数字不是日期
	} {
		if got := normalizeModelName(in); got != want {
			t.Errorf("normalizeModelName(%q) = %q，应为 %q", in, got, want)
		}
	}
}

func TestResolveModelAlias(t *testing.T) {
	catalog := map[string]bool{"claude-sonnet-5-5": true, "claude-opus-5-5": true, "claude-haiku-4.5": true}
	known := func(m string) bool { return catalog[m] }
	rules, err := parseAliasRules("# 注释\n\nclaude-3*haiku* => claude-haiku-4.5\ngpt-4o=>claude-sonnet-5-5")
	if err != nil {
		t.Fatal(err)
	}
	rules = append(rules, presetAliases...)
	cases := []struct{ in, target, rule string }{
		{"claude-sonnet-5-5", "claude-sonnet-5-5", ""},                       // 目录里有，原样
		{"claude-sonnet-5-5-20261015", "claude-sonnet-5-5", ""},              // 去掉日期后有
		{"claude-opus-5-5[1m]", "claude-opus-5-5", ""},                       // 去掉 [1m] 后有
		{"claude-3-5-haiku-20241022", "claude-haiku-4.5", "claude-3*haiku*"}, // 自定义规则
		{"GPT-4o", "claude-sonnet-5-5", "gpt-4o"},                            // 大小写不敏感
		{"claude-sonnet-9", "claude-sonnet-9", ""},                           // 都不匹配：交给执行层报不存在
	}
	for _, c := range cases {
		res := resolveModelAlias(c.in, rules, known)
		rule := ""
		if res.Rule != nil {
			rule = res.Rule.Pattern
		}
		if res.Target != c.target || rule != c.rule {
			t.Errorf("%s → %s（规则 %q），应为 %s（规则 %q）", c.in, res.Target, rule, c.target, c.rule)
		}
	}
}

func TestParseAliasRulesErrors(t *testing.T) {
	for text, want := range map[string]string{
		"a => b\nno arrow":   "第 2 行",
		"=> target":          "第 1 行",
		"pattern =>":         "第 1 行",
		"a => claude-*":      "通配符",
		"a => claude sonnet": "空格",
	} {
		if _, err := parseAliasRules(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v，应包含 %q", text, err, want)
		}
	}
}
