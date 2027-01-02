package codex

import (
	"bytes"
	"io"
	"net/http"
	"strings"
)

// 历史里上游认不出的推理条目（upstream.Request.RepairReasoning）。对话换过来源（别的账号池、别的服务）、或者客户端没把
// 加密内容存下来时，历史里会留下上游认不出的推理条目，之后每一轮都带着它被拒，对话就此卡住。线上见过的两种：
//   - 有 ID、没有加密内容：store 为 false 时上游没存条目，按 ID 找不到（404 "Item with id … not found"），带明文内容的
//     按内容太长拒绝（400 array_above_max_length）。真号实测也有不拒绝的（紧挨着函数调用的），但上游不看它，输入 Token 和
//     去掉后一样。留着没有用处，发送前就去掉（见 dropBareReasoning）；
//   - 加密内容验证不过（400 invalid_encrypted_content）：要上游说了才知道，被拒后去掉再重发一次（见
//     dropRejectedReasoning）。
//
// 去掉后模型看不到那几段旧推理，正文和工具调用都还在。

const (
	// encryptedRejectedCode 是上游验证不过加密内容的错误代码（线上见过）。
	encryptedRejectedCode = "invalid_encrypted_content"
	// encryptedPrefix 是上游自己签发的加密内容的开头（线上见过的都是；被拒的请求里混着的别的来源的都不是）。
	encryptedPrefix = "gAAAA"
)

// encryptedContent 返回推理条目的加密内容（没有时为空）；ok 报告 it 是不是推理条目。
func encryptedContent(it any) (enc string, ok bool) {
	item, _ := it.(map[string]any)
	if item["type"] != "reasoning" {
		return "", false
	}
	enc, _ = item["encrypted_content"].(string)
	return strings.TrimSpace(enc), true
}

// dropInput 去掉 input 里 drop 认出的条目，返回去掉的个数。换上新的列表，不改原来的。
func dropInput(body map[string]any, drop func(it any) bool) int {
	items, _ := body["input"].([]any)
	kept := make([]any, 0, len(items))
	for _, it := range items {
		if !drop(it) {
			kept = append(kept, it)
		}
	}
	n := len(items) - len(kept)
	if n > 0 {
		body["input"] = kept
	}
	return n
}

// dropBareReasoning 去掉有 ID、没有加密内容的推理条目，返回去掉的个数。store 为 true 时上游可能存着条目，不动。
func dropBareReasoning(body map[string]any) int {
	if body["store"] == true {
		return 0
	}
	return dropInput(body, func(it any) bool {
		enc, ok := encryptedContent(it)
		if !ok || enc != "" {
			return false
		}
		id, _ := it.(map[string]any)["id"].(string)
		return id != ""
	})
}

// dropRejectedReasoning 在上游验证不过加密内容后去掉推理条目，返回去掉的个数：先只去掉看得出不是上游签发的，上游自己
// 签发的（可能是这一轮刚给的）留着；都像是上游签发的、分不出哪条不对时全部去掉。
func dropRejectedReasoning(body map[string]any) int {
	n := dropInput(body, func(it any) bool {
		enc, ok := encryptedContent(it)
		return ok && enc != "" && !strings.HasPrefix(enc, encryptedPrefix)
	})
	if n > 0 {
		return n
	}
	return dropInput(body, func(it any) bool {
		enc, ok := encryptedContent(it)
		return ok && enc != ""
	})
}

// encryptedRejected 报告 HTTP 响应是不是加密内容验证不过。读过的错误体放回 resp.Body，调用方照常处理。
func encryptedRejected(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, controlBodyLimit))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
	return parseAPIError(raw).Code == encryptedRejectedCode
}
