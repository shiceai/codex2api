package codex

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// Codex 的事件流里有 response.metadata 事件（内容审核的元数据，实抓），WebSocket 上还有 codex.response.metadata（上游
// 的响应头，如轮次状态）：
//   - response.metadata 只交给官方 Codex 客户端（请求带 Originator 头，CLI 和 IDE 插件都带），它们会用；公开 API 没有
//     这个事件，别的客户端不认（OpenAI SDK 的流式助手遇到不认识的事件会报错），不交给它们（见 clientRewrite）。Chat、
//     Anthropic 入站转换时也忽略。
//   - 事件带 headers 时，去掉不该给客户端的：逐跳头和 Connection 里点名的头、内容头、凭据和 Cookie、账号和组织身份、
//     安装身份和轮次元数据，以及上游的模型目录版本标记（x-models-etag）：网关给 CLI 的目录经过筛选和改写，不带
//     ETag，CLI 拿到上游的标记会以为目录变了，每个响应后都重新取一次（几百 KB）。

// hiddenHeaders 是 response.metadata 的 headers 里不交给客户端的头（小写）。
var hiddenHeaders = map[string]bool{
	// 逐跳头、内容头
	"connection": true, "keep-alive": true, "proxy-connection": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "content-length": true, "content-type": true, "content-encoding": true,
	// 凭据和 Cookie
	"authorization": true, "x-api-key": true, "www-authenticate": true, "authentication-info": true,
	"proxy-authenticate": true, "proxy-authorization": true, "proxy-authentication-info": true,
	"cookie": true, "cookie2": true, "set-cookie": true, "set-cookie2": true,
	// 账号和组织身份、安装身份、轮次元数据
	"chatgpt-account-id": true, "chatgpt-organization-id": true, "chatgpt-org-id": true, "chatgpt-project-id": true,
	"openai-organization": true, "openai-project": true, "x-openai-organization": true, "x-openai-project": true,
	"x-codex-installation-id": true, "x-codex-turn-metadata": true,
	// 上游的模型目录版本标记
	"x-models-etag": true,
}

// clientRewrite 返回交给这个客户端（h 是它的请求头）的事件流的改写钩子：官方 Codex 客户端的只去掉 headers 里不该给的
// 头（见 stripMetadataHeaders），别的客户端另外拿走 response.metadata。
func clientRewrite(h http.Header) func(typ string, data []byte) []byte {
	if h.Get("Originator") != "" {
		return stripMetadataHeaders
	}
	return func(typ string, data []byte) []byte {
		if typ == "response.metadata" {
			return []byte{}
		}
		return stripMetadataHeaders(typ, data)
	}
}

// stripMetadataHeaders 是事件流的改写钩子（见 upstream.Stream.SetRewrite）：去掉 response.metadata 的 headers 里
// 不该给客户端的头，其余字段不动。不是这类事件、没有 headers 或没有要去掉的时返回 nil（原样交出）。
func stripMetadataHeaders(typ string, data []byte) []byte {
	if typ != "response.metadata" && typ != "codex.response.metadata" {
		return nil
	}
	var ev map[string]json.RawMessage
	if json.Unmarshal(data, &ev) != nil {
		return nil
	}
	var headers map[string]json.RawMessage
	if json.Unmarshal(ev["headers"], &headers) != nil || len(headers) == 0 {
		return nil
	}
	named := connectionOptions(headers)
	removed := false
	for name := range headers {
		n := strings.ToLower(strings.TrimSpace(name))
		if hiddenHeaders[n] || named[n] || strings.HasPrefix(n, "sec-websocket-") {
			delete(headers, name)
			removed = true
		}
	}
	if !removed {
		return nil
	}
	h, err := marshalJSON(headers)
	if err != nil {
		return nil
	}
	ev["headers"] = h
	out, err := marshalJSON(ev)
	if err != nil {
		return nil
	}
	return out
}

// connectionOptions 取 Connection 头里点名的逐跳头（小写），值可以是字符串或字符串数组。
func connectionOptions(headers map[string]json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for name, raw := range headers {
		if !strings.EqualFold(strings.TrimSpace(name), "connection") {
			continue
		}
		var values []string
		var one string
		if json.Unmarshal(raw, &one) == nil {
			values = []string{one}
		} else {
			_ = json.Unmarshal(raw, &values)
		}
		for _, v := range values {
			for _, opt := range strings.Split(v, ",") {
				if opt = strings.ToLower(strings.TrimSpace(opt)); opt != "" {
					out[opt] = true
				}
			}
		}
	}
	return out
}

// marshalJSON 编码成单行 JSON，不转义 <、>、&（和上游原文一致）。
func marshalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}
