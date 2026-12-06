package chat2responses

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shiceai/codex2api/internal/convert"
)

// ConvertResponse 把 Responses 的响应对象转成 chat.completion（一个 choice）：正文拼成 content，思考摘要拼成
// reasoning_content，工具调用转成 tool_calls，联网搜索的引用转成 annotations。model 是客户端请求的模型名。
func ConvertResponse(raw []byte, model string) ([]byte, error) {
	resp, err := convert.ParseResponse(raw)
	if err != nil {
		return nil, err
	}
	var content, refusal, reasoning strings.Builder
	var annotations, calls []any
	for _, it := range resp.Output {
		switch it.Type {
		case "message":
			for _, p := range it.Content {
				switch p.Type {
				case "output_text":
					offset := utf8.RuneCountInString(content.String())
					for _, a := range p.Annotations {
						if a.Type == "url_citation" {
							annotations = append(annotations, urlCitation(a, offset))
						}
					}
					content.WriteString(p.Text)
				case "refusal":
					refusal.WriteString(p.Refusal)
				}
			}
		case "reasoning":
			for _, p := range it.Summary {
				if p.Text == "" {
					continue
				}
				if reasoning.Len() > 0 {
					reasoning.WriteString("\n\n")
				}
				reasoning.WriteString(p.Text)
			}
		case "function_call":
			calls = append(calls, map[string]any{"id": it.CallID, "type": "function",
				"function": map[string]any{"name": it.Name, "arguments": it.Arguments}})
		case "custom_tool_call":
			calls = append(calls, map[string]any{"id": it.CallID, "type": "custom",
				"custom": map[string]any{"name": it.Name, "input": it.Input}})
		}
	}
	msg := map[string]any{"role": "assistant", "content": nil, "refusal": nil}
	if content.Len() > 0 {
		msg["content"] = content.String()
	}
	if refusal.Len() > 0 {
		msg["refusal"] = refusal.String()
	}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(annotations) > 0 {
		msg["annotations"] = annotations
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	created := resp.CreatedAt
	if created == 0 {
		created = time.Now().Unix()
	}
	out := map[string]any{
		"id": convert.NewID("chatcmpl-"), "object": "chat.completion", "created": created, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "logprobs": nil,
			"finish_reason": finishReason(resp, len(calls) > 0)}},
	}
	if resp.Usage != nil {
		out["usage"] = usage(resp.Usage)
	}
	return convert.Marshal(out), nil
}

// finishReason：有工具调用是 tool_calls；没完成的按原因是 length、content_filter；其余是 stop。
func finishReason(resp *convert.Response, toolCalls bool) string {
	switch {
	case toolCalls:
		return "tool_calls"
	case resp.IncompleteReason() == "max_output_tokens":
		return "length"
	case resp.IncompleteReason() == "content_filter":
		return "content_filter"
	}
	return "stop"
}

// usage 把 Responses 的用量转成 Chat 的：输入含读缓存，输出含思考，明细分别列出。
func usage(u *convert.Usage) map[string]any {
	return map[string]any{
		"prompt_tokens": u.InputTokens, "completion_tokens": u.OutputTokens, "total_tokens": u.InputTokens + u.OutputTokens,
		"prompt_tokens_details":     map[string]any{"cached_tokens": u.Cached()},
		"completion_tokens_details": map[string]any{"reasoning_tokens": u.Reasoning()},
	}
}

// urlCitation 转一条引用，位置加上前面几段正文的长度（按字符计）。
func urlCitation(a convert.Annotation, offset int) map[string]any {
	return map[string]any{"type": "url_citation", "url_citation": map[string]any{
		"url": a.URL, "title": a.Title, "start_index": a.StartIndex + offset, "end_index": a.EndIndex + offset}}
}
