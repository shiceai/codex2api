package relay

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 请求的结构摘要（store.UsageRequestSummary）：从 Responses 请求体（中间格式）里数出条数、文字长度、图片、工具和
// 生成参数，不含任何文字内容，默认对每个上游返回了错误的请求都记，排查上游为什么拒绝；上游删了推理的请求也记，排查
// 推理为什么没用上。

// requestSummary 是 body 的结构摘要，up 是发出的那次请求：增量续接时另记实际发出的部分（up.Sent）。
func requestSummary(body []byte, up *upstream.Call) *store.UsageRequestSummary {
	s := summarizeRequest(body, len(up.Sent))
	if up.Incremental {
		s.Sent = summarizeRequest(up.Sent, len(up.Sent))
	}
	return s
}

// summarizeRequest 数出 body 的结构，bytes 是发给上游的请求体的字节数。
func summarizeRequest(body []byte, bytes int) *store.UsageRequestSummary {
	s := &store.UsageRequestSummary{Bytes: bytes}
	if !gjson.ValidBytes(body) {
		return s
	}
	req := gjson.ParseBytes(body)
	media := map[string]*store.UsageMedia{}
	s.SystemChars = utf8.RuneCountInString(req.Get("instructions").String())
	input := req.Get("input")
	if input.Type == gjson.String {
		s.Turns = 1
		s.Items = map[string]int{"message": 1}
		s.Roles = map[string]int{"user": 1}
		s.TextChars = utf8.RuneCountInString(input.String())
	}
	input.ForEach(func(_, item gjson.Result) bool {
		s.Turns++
		typ := item.Get("type").String()
		if s.Items == nil {
			s.Items = map[string]int{}
		}
		if typ == "" {
			s.Items["message"]++
		} else {
			s.Items[typ]++
		}
		switch typ {
		case "function_call", "custom_tool_call", "local_shell_call":
			s.FunctionCalls++
			s.TextChars += utf8.RuneCountInString(item.Get("arguments").String() + item.Get("input").String())
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			s.FunctionResponses++
			// 输出是字符串或内容数组（文字、图片、文件），数组里的图片、文件计进媒体，不按原文计进文字。
			countContent(s, media, item.Get("output"))
		case "", "message":
			role := item.Get("role").String()
			if role != "" {
				if s.Roles == nil {
					s.Roles = map[string]int{}
				}
				s.Roles[role]++
			}
			countContent(s, media, item.Get("content"))
		case "reasoning":
			item.Get("summary.#.text").ForEach(func(_, t gjson.Result) bool {
				s.TextChars += utf8.RuneCountInString(t.String())
				return true
			})
		}
		return true
	})
	// 生图、改图（OpenAI Images）：prompt 记作一条用户消息，images、mask 计进图片。
	if prompt := req.Get("prompt"); prompt.Type == gjson.String && !input.Exists() {
		s.Turns, s.Roles = 1, map[string]int{"user": 1}
		s.TextChars = utf8.RuneCountInString(prompt.String())
		req.Get("images.#.image_url").ForEach(func(_, u gjson.Result) bool {
			countMedia(media, u.String(), "image/*")
			return true
		})
		if u := req.Get("mask.image_url"); u.Exists() {
			countMedia(media, u.String(), "image/*")
		}
	}
	mts := make([]string, 0, len(media))
	for mt := range media {
		mts = append(mts, mt)
	}
	sort.Strings(mts)
	for _, mt := range mts {
		s.Media = append(s.Media, *media[mt])
	}
	req.Get("tools").ForEach(func(_, t gjson.Result) bool {
		if typ := t.Get("type").String(); typ == "function" || typ == "custom" {
			s.Tools++
		} else if typ != "" {
			s.OtherTools = append(s.OtherTools, typ)
		}
		return true
	})
	sort.Strings(s.OtherTools)
	g := map[string]any{}
	if v := req.Get("max_output_tokens"); v.Exists() {
		g["max_output_tokens"] = v.Int()
	}
	if v := req.Get("reasoning.effort"); v.Exists() {
		g["effort"] = v.String()
	}
	if v := req.Get("reasoning.summary"); v.Exists() {
		g["summary"] = v.String()
	}
	if len(g) > 0 {
		s.Generation = g
	}
	return s
}

// countContent 把一条消息的内容计入摘要：文字的字符数、图片和文件（按媒体类型）。content 可以是字符串。
func countContent(s *store.UsageRequestSummary, media map[string]*store.UsageMedia, content gjson.Result) {
	if content.Type == gjson.String {
		s.TextChars += utf8.RuneCountInString(content.String())
		return
	}
	content.ForEach(func(_, part gjson.Result) bool {
		switch part.Get("type").String() {
		case "input_text", "output_text":
			s.TextChars += utf8.RuneCountInString(part.Get("text").String())
		case "input_image":
			countMedia(media, part.Get("image_url").String(), "image/*")
		case "input_file":
			countMedia(media, part.Get("file_data").String(), "application/octet-stream")
		}
		return true
	})
}

// countMedia 计一个图片或文件：data URL 按媒体类型和解码后的大小计，其余（URL、文件 ID）只计个数。
func countMedia(media map[string]*store.UsageMedia, ref, fallback string) {
	mt, data := fallback, ""
	if rest, ok := strings.CutPrefix(ref, "data:"); ok {
		if meta, payload, ok := strings.Cut(rest, ","); ok {
			mt, data = strings.TrimSuffix(meta, ";base64"), payload
		}
	}
	if media[mt] == nil {
		media[mt] = &store.UsageMedia{MimeType: mt}
	}
	m := media[mt]
	if data != "" {
		m.Count++
		m.Bytes += len(data) * 3 / 4 // base64 解码后的大小
	} else {
		m.Files++
	}
}
