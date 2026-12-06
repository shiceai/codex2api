package anthropic2responses

import (
	"encoding/json"
	"strings"
)

// CountTokens 本地估算 Messages 请求的输入 token（count_tokens 用，上游没有计数接口）：先按发上游的规则转换（请求有
// 问题时返回同样的错误），再数转换结果里的文字：消息正文、工具调用的参数和结果、工具定义。图片、文件和加密的思考内容
// 不数。只是估算，和上游实际计的会有出入。
func CountTokens(raw []byte) (int, error) {
	c, err := ConvertRequest(raw, Options{})
	if err != nil {
		return 0, err
	}
	var body struct {
		Input []map[string]any  `json:"input"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(c.Body, &body); err != nil {
		return 0, err
	}
	var sb strings.Builder
	for _, it := range body.Input {
		collectText(&sb, it)
	}
	for _, t := range body.Tools {
		sb.Write(t)
	}
	return estimateTokens(sb.String()), nil
}

// collectText 收集一个输入项里要数的文字：text、arguments、output 等字符串，跳过图片、文件数据和加密的思考内容。
func collectText(sb *strings.Builder, v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, vv := range x {
			switch k {
			case "type", "role", "call_id", "image_url", "file_data", "file_url", "file_id", "filename",
				"encrypted_content", "detail":
				continue
			}
			collectText(sb, vv)
		}
	case []any:
		for _, vv := range x {
			collectText(sb, vv)
		}
	case string:
		sb.WriteString(x)
	}
}

// estimateTokens：西文按 4 个字符 1 个 token，其它字符每个按 4.5 个西文字符算（经验规则）。
func estimateTokens(s string) int {
	units := 0.0
	for _, r := range s {
		if r < 0x80 {
			units++
		} else {
			units += 4.5
		}
	}
	n := int(units/4 + 0.5)
	if n < 1 && s != "" {
		n = 1
	}
	return n
}
