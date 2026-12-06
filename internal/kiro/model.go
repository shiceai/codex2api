package kiro

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// 模型名和思考参数的规则（未实抓核对；模型能力随上游变化，以后按实测调整）。

const maxModelIDLen = 256

// NormalizeModel 把客户端写的模型名换成 Kiro 的模型 ID：Anthropic 风格的 Claude ID（带日期、-latest、
// -thinking 后缀、连字符版本、旧式 claude-3-5-sonnet 顺序）规范成 claude-<系列>-<主>.<次>，
// 其它合法 ID 原样返回，能不能用由上游判断。
func NormalizeModel(model string) (string, error) {
	m := strings.TrimSpace(model)
	switch {
	case m == "":
		return "", errors.New("model: field required")
	case len(m) > maxModelIDLen:
		return "", errors.New("model: too long")
	case strings.IndexFunc(m, unicode.IsControl) >= 0:
		return "", errors.New("model: contains control characters")
	}
	if n, ok := normalizeClaude(m); ok {
		return n, nil
	}
	if base, ok := strings.CutSuffix(strings.ToLower(m), "-thinking"); ok && usesGPTEffort(base) {
		return base, nil
	}
	return m, nil
}

// OfficialModelID 把 Kiro 目录里的 Claude 模型 ID 换成 Anthropic 官方 API 的写法（版本号用连字符，
// claude-opus-5.5 → claude-opus-5-5），对外列模型时用；其它模型和认不出的写法原样返回。
func OfficialModelID(id string) string {
	if n, ok := normalizeClaude(id); ok && n == strings.ToLower(id) {
		return strings.ReplaceAll(n, ".", "-")
	}
	return id
}

var claudeFamilies = []string{"sonnet", "opus", "haiku", "fable", "mythos"}

func normalizeClaude(model string) (string, bool) {
	n := strings.ToLower(model)
	for {
		stripped := false
		for _, suffix := range []string{"-thinking", "-latest"} {
			if s, ok := strings.CutSuffix(n, suffix); ok {
				n, stripped = s, true
			}
		}
		if !stripped {
			break
		}
	}
	if i := strings.LastIndexByte(n, '-'); i >= 0 && len(n)-i-1 == 8 && allDigits(n[i+1:]) {
		n = n[:i] // 日期后缀
	}
	body, ok := strings.CutPrefix(n, "claude-")
	if !ok {
		return "", false
	}
	for _, family := range claudeFamilies {
		if rest, ok := strings.CutPrefix(body, family); ok {
			rest = strings.TrimPrefix(strings.TrimPrefix(rest, "-"), ".")
			v, ok := canonicalVersion(strings.Split(rest, "-"))
			if !ok {
				return "", false
			}
			return fmt.Sprintf("claude-%s-%s", family, v), true
		}
	}
	// 旧式：系列名在版本之后，如 claude-3-5-sonnet。
	parts := strings.Split(body, "-")
	for i, p := range parts {
		for _, family := range claudeFamilies {
			if p == family {
				if i == 0 || i+1 != len(parts) {
					return "", false
				}
				v, ok := canonicalVersion(parts[:i])
				if !ok {
					return "", false
				}
				return fmt.Sprintf("claude-%s-%s", family, v), true
			}
		}
	}
	return "", false
}

// canonicalVersion：["4","5"] → 4.5，["4.5"] → 4.5，["4"] → 4。
func canonicalVersion(parts []string) (string, bool) {
	if len(parts) == 0 || parts[0] == "" {
		return "", false
	}
	first := parts[0]
	if len(parts) == 1 && strings.Contains(first, ".") {
		for _, p := range strings.Split(first, ".") {
			if p == "" || !allDigits(p) {
				return "", false
			}
		}
		return first, true
	}
	if !allDigits(first) {
		return "", false
	}
	switch {
	case len(parts) == 1:
		return first, true
	case len(parts) == 2 && allDigits(parts[1]) && parts[1] != "":
		return first + "." + parts[1], true
	}
	return "", false
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// usesGPTEffort：GPT-5.6 系列，思考强度放在 additionalModelRequestFields.reasoning。
func usesGPTEffort(model string) bool {
	switch strings.ToLower(model) {
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return true
	}
	return false
}

// usesReasoningField：思考强度放在 reasoning.effort（而不是 output_config.effort）的模型。
// Grok 4.7 的上游 schema 不认 output_config（400 "property 'output_config' is not defined"）。
func usesReasoningField(model string) bool {
	return usesGPTEffort(model) || strings.EqualFold(model, "grok-4.7")
}

// supportsNativeReasoning：已知接受原生思考强度字段的模型，其余模型带了会 400
// "additionalModelRequestFields is not supported for this model"。
func supportsNativeReasoning(model string) bool {
	if usesReasoningField(model) {
		return true
	}
	m := strings.ToLower(model)
	switch m {
	case "claude-opus-4.6", "claude-opus-4.7", "claude-opus-4.8", "claude-sonnet-4.6":
		return true
	}
	for _, s := range []string{"fable-5", "mythos-5", "sonnet-5", "opus-5", "haiku-5", "claude-5"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// supportsXHigh：xhigh 之前的已知模型（4.5、4.6 代）降成 high，其余照传。
func supportsXHigh(model string) bool {
	switch strings.ToLower(model) {
	case "claude-opus-4.6", "claude-sonnet-4.6", "claude-opus-4.5", "claude-sonnet-4.5", "claude-haiku-4.5":
		return false
	}
	return true
}

// effortFromBudget 把 thinking.budget_tokens 换成思考强度。
func effortFromBudget(tokens int) string {
	switch {
	case tokens <= 4000:
		return "low"
	case tokens <= 16000:
		return "medium"
	case tokens <= 64000:
		return "high"
	}
	return "xhigh"
}

// normalizeEffort 把思考强度规范到模型接受的值：不认识的按 high；none 只有 GPT 接受；xhigh 不支持时降为 high；
// Grok 的 max 降为 xhigh。
func normalizeEffort(model, raw string) string {
	e := strings.ToLower(strings.TrimSpace(raw))
	switch e {
	case "none":
		if usesGPTEffort(model) {
			return e
		}
		return "high"
	case "low", "medium", "high":
		return e
	case "xhigh":
		if supportsXHigh(model) {
			return e
		}
		return "high"
	case "max":
		if strings.EqualFold(model, "grok-4.7") {
			return "xhigh"
		}
		return e
	}
	return "high"
}

// omitsThinkingByDefault：官方 API 不写 thinking.display 时不返回思考文字（只给签名）的模型：Opus 4.7 及以后、
// Sonnet 5 及以后、Fable、Mythos；更早的模型（含 Haiku）默认返回思考摘要。model 是 Kiro 的模型 ID。
func omitsThinkingByDefault(model string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-")
	if !ok {
		return false
	}
	family, version, _ := strings.Cut(rest, "-")
	majorText, minorText, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil {
		return false
	}
	minor, _ := strconv.Atoi(minorText)
	switch family {
	case "fable", "mythos":
		return true
	case "opus":
		return major > 4 || major == 4 && minor >= 7
	case "sonnet":
		return major >= 5
	}
	return false
}

// keepsPriorThinking：上游会接受已结束回合里的思考历史的模型（新模型）；其余模型只回放当前回合的思考。
func keepsPriorThinking(model string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-")
	if !ok {
		return false
	}
	family, version, _ := strings.Cut(rest, "-")
	if g, err := strconv.Atoi(family); err == nil {
		return g >= 5
	}
	nums := strings.FieldsFunc(version, func(r rune) bool { return r == '.' || r == '-' })
	major, minor := -1, 0
	if len(nums) > 0 {
		if v, err := strconv.Atoi(nums[0]); err == nil {
			major = v
		}
	}
	if len(nums) > 1 {
		if v, err := strconv.Atoi(nums[1]); err == nil {
			minor = v
		}
	}
	if major < 0 {
		return false
	}
	switch family {
	case "opus":
		return major > 4 || major == 4 && minor >= 5
	case "sonnet":
		return major > 4 || major == 4 && minor >= 6
	}
	return major >= 5
}
