package kiro

import "testing"

func TestNormalizeModel(t *testing.T) {
	cases := map[string]string{
		"claude-sonnet-4-5-20250929":  "claude-sonnet-4.5",
		"claude-sonnet-4-5":           "claude-sonnet-4.5",
		"claude-sonnet-4.5":           "claude-sonnet-4.5",
		"Claude-Opus-4-6-thinking":    "claude-opus-4.6",
		"claude-opus-5-5":             "claude-opus-5.5",
		"claude-haiku-5-5-latest":     "claude-haiku-5.5",
		"claude-3-5-sonnet-20241022":  "claude-sonnet-3.5",
		"claude-3-7-sonnet-latest":    "claude-sonnet-3.7",
		"claude-sonnet-5":             "claude-sonnet-5",
		"gpt-5.6-sol-thinking":        "gpt-5.6-sol",
		"gpt-5.6-sol":                 "gpt-5.6-sol",
		"grok-4.7":                    "grok-4.7",
		"deepseek-3.2":                "deepseek-3.2",
		"claude-sonnet-4-5-extra-bit": "claude-sonnet-4-5-extra-bit", // 认不出的 Claude 写法原样透传
	}
	for in, want := range cases {
		got, err := NormalizeModel(in)
		if err != nil || got != want {
			t.Errorf("NormalizeModel(%q) = %q, %v；想要 %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "  ", "a\nb", string(make([]byte, 300))} {
		if _, err := NormalizeModel(bad); err == nil {
			t.Errorf("NormalizeModel(%q) 应报错", bad)
		}
	}
}

func TestOfficialModelID(t *testing.T) {
	cases := map[string]string{
		"claude-opus-5.5":    "claude-opus-5-5",
		"claude-sonnet-4.6":  "claude-sonnet-4-6",
		"claude-haiku-4.5":   "claude-haiku-4-5",
		"claude-sonnet-5":    "claude-sonnet-5",
		"claude-fable-5.2":   "claude-fable-5-2",
		"claude-opus-5-5":    "claude-opus-5-5",
		"claude-sonnet-4.5x": "claude-sonnet-4.5x", // 认不出的原样返回
		"gpt-5.6-sol":        "gpt-5.6-sol",
		"grok-4.7":           "grok-4.7",
		"deepseek-3.2":       "deepseek-3.2",
		"auto":               "auto",
	}
	for in, want := range cases {
		if got := OfficialModelID(in); got != want {
			t.Errorf("OfficialModelID(%q) = %q；想要 %q", in, got, want)
		}
	}
}

func TestEffortRules(t *testing.T) {
	cases := []struct{ model, raw, want string }{
		{"claude-sonnet-5.5", "xhigh", "xhigh"},
		{"claude-sonnet-4.6", "xhigh", "high"},
		{"claude-opus-4.8", "XHIGH", "xhigh"},
		{"claude-sonnet-5.5", "none", "high"},
		{"gpt-5.6-sol", "none", "none"},
		{"grok-4.7", "max", "xhigh"},
		{"claude-sonnet-5.5", "turbo", "high"},
		{"claude-sonnet-5.5", "", "high"},
	}
	for _, c := range cases {
		if got := normalizeEffort(c.model, c.raw); got != c.want {
			t.Errorf("normalizeEffort(%q, %q) = %q；想要 %q", c.model, c.raw, got, c.want)
		}
	}
	for tokens, want := range map[int]string{1024: "low", 4000: "low", 10000: "medium", 20000: "high", 100000: "xhigh"} {
		if got := effortFromBudget(tokens); got != want {
			t.Errorf("effortFromBudget(%d) = %q；想要 %q", tokens, got, want)
		}
	}
	for model, want := range map[string]bool{
		"claude-sonnet-4.5": false, "claude-sonnet-4.6": true, "claude-opus-4.6": true, "claude-haiku-5.5": true,
		"claude-sonnet-5.5": true, "gpt-5.6-terra": true, "grok-4.7": true, "deepseek-3.2": false,
	} {
		if got := supportsNativeReasoning(model); got != want {
			t.Errorf("supportsNativeReasoning(%q) = %v", model, got)
		}
	}
	for model, want := range map[string]bool{
		"claude-opus-4.5": true, "claude-opus-4.1": false, "claude-sonnet-4.6": true, "claude-sonnet-4.5": false,
		"claude-haiku-5.5": true, "claude-haiku-4.5": false, "claude-fable-5": true, "gpt-5.6-sol": false,
	} {
		if got := keepsPriorThinking(model); got != want {
			t.Errorf("keepsPriorThinking(%q) = %v", model, got)
		}
	}
}
