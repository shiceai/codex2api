package relay

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 用户输入的长度上限（upstream.InputLimiter）：官方客户端在本地拦下太长的用户输入，不发给上游；经网关的其他客户端
// （SDK、别的工具）没有这道检查，网关在选号前照样拦下，上游不会收到官方客户端发不出的请求。返回的错误和上游拒绝
// 超长输入时一样（400、context_length_exceeded），客户端照常处理。

// inputTooLarge 是上游拒绝超长输入时的错误代码和说明（上游原文），网关拦下时原样返回。
const (
	inputTooLargeCode    = "context_length_exceeded"
	inputTooLargeMessage = "Your input exceeds the context window of this model. Please adjust your input and try again."
)

// checkInput 检查生成请求里每条用户消息的文字有没有超过适配给的上限；超过时记一条用量（没有账号、不发上游）并返回
// 和上游拒绝时一样的 400。适配没有上限、生图改图请求不查。
func (r *Relay) checkInput(ctx context.Context, req Request, start time.Time) *Error {
	l, ok := r.up.(upstream.InputLimiter)
	if !ok || req.Op != upstream.OpResponses {
		return nil
	}
	limit := l.MaxInputChars()
	if limit <= 0 {
		return nil
	}
	chars := longestUserInput(req.Body, limit)
	if chars <= limit {
		return nil
	}
	slog.InfoContext(ctx, "用户输入超长，没有发往上游", "chars", chars, "limit", limit)
	r.enqueueUsage(r.rejectedRecord(ctx, req, start, 0, http.StatusBadRequest, store.UsageDetail{
		Error: &store.UsageError{Kind: KindInputTooLarge,
			Message: fmt.Sprintf("一条用户消息 %d 字符，超过官方客户端的上限 %d 字符", chars, limit)},
		Request: summarizeRequest(req.Body, len(req.Body)),
	}))
	return &Error{Status: http.StatusBadRequest, Code: "INVALID_ARGUMENT", UpstreamCode: inputTooLargeCode,
		Message: inputTooLargeMessage, Err: fmt.Errorf("user input %d chars exceeds %d", chars, limit)}
}

// longestUserInput 返回 Responses 请求体里最长的一条用户消息的文字字符数（input 是字符串时算一条用户消息）；只数
// 文字，图片、文件不算，开发者消息、工具结果等别的条目不看。只关心有没有超过 limit：JSON 里一个字符至少占一个字节，
// 原文不超过 limit 字节的部分不用数。
func longestUserInput(body []byte, limit int) int {
	if len(body) <= limit {
		return 0
	}
	input := gjson.GetBytes(body, "input")
	if input.Type == gjson.String {
		return utf8.RuneCountInString(input.String())
	}
	longest := 0
	input.ForEach(func(_, item gjson.Result) bool {
		if len(item.Raw) <= limit || item.Get("role").String() != "user" {
			return true
		}
		if typ := item.Get("type").String(); typ != "" && typ != "message" {
			return true
		}
		n := 0
		content := item.Get("content")
		if content.Type == gjson.String {
			n = utf8.RuneCountInString(content.String())
		} else {
			content.ForEach(func(_, part gjson.Result) bool {
				if part.Get("type").String() == "input_text" {
					n += utf8.RuneCountInString(part.Get("text").String())
				}
				return true
			})
		}
		longest = max(longest, n)
		return longest <= limit
	})
	return longest
}
