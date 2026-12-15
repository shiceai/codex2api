package server

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/relay"
)

// 没有会话标识时按对话开头的内容认对话（relay.Request.ContentKey，选号和上游连接都按它）：同一个对话每一轮的开头不变，
// 即 instructions、第一条用户消息之前的 system 和 developer 消息、第一条用户消息的文字；后面的消息和工具不算。客户端常把
// 时间、打开的文件这类每轮会变的内容附在提示词末尾，或作为 <system-reminder> 放在第一条用户消息前面，所以提示词只取
// 开头 contentHead 个字，第一条用户消息去掉开头的 <system-reminder> 段。

// withContentAffinity 在请求没有会话标识时按请求体（已转成 Responses）算内容指纹。
func withContentAffinity(req *relay.Request) {
	if req.Session == "" {
		req.ContentKey = contentKey(req.Body)
	}
}

// contentKey 返回 Responses 请求体开头内容的指纹；没有带文字的用户消息时为空（不粘）。
func contentKey(body []byte) string {
	in := gjson.ParseBytes(body)
	h := sha256.New()
	part := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	part(head(in.Get("instructions").String()))
	input := in.Get("input")
	first := ""
	if input.Type == gjson.String {
		first = stripReminders(input.String())
	} else {
		for _, it := range input.Array() {
			if t := it.Get("type").String(); t != "" && t != "message" {
				continue
			}
			switch it.Get("role").String() {
			case "system", "developer":
				part(head(messageText(it.Get("content"))))
				continue
			case "user":
				first = stripReminders(messageText(it.Get("content")))
			default:
				continue
			}
			break
		}
	}
	if first == "" {
		return ""
	}
	part(first)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// contentHead 是提示词（instructions、开头的 system 和 developer 消息）算进指纹的字数。
const contentHead = 2000

// head 返回 s 的前 contentHead 个字。
func head(s string) string {
	n := 0
	for i := range s {
		if n == contentHead {
			return s[:i]
		}
		n++
	}
	return s
}

// stripReminders 去掉开头的 <system-reminder>…</system-reminder> 段（不分大小写，可以有几段）；去掉后没有文字时原样返回。
func stripReminders(s string) string {
	const open, closing = "<system-reminder>", "</system-reminder>"
	rest := strings.TrimLeft(s, " \t\r\n")
	for len(rest) >= len(open) && strings.EqualFold(rest[:len(open)], open) {
		end := indexFold(rest, closing)
		if end < 0 {
			break
		}
		rest = strings.TrimLeft(rest[end+len(closing):], " \t\r\n")
	}
	if rest == "" {
		return s
	}
	return rest
}

// indexFold 返回 sub（ASCII）在 s 里不分大小写第一次出现的位置，没有时为 -1。
func indexFold(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// messageText 取消息内容里的文字：字符串原样，数组里各段的 text 用换行连起来（图片、文件不算）。
func messageText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	out := ""
	for _, p := range content.Array() {
		if t := p.Get("text"); t.Type == gjson.String {
			if out != "" {
				out += "\n"
			}
			out += t.String()
		}
	}
	return out
}
