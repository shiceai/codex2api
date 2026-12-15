package codex

import (
	"strings"

	"github.com/tidwall/gjson"
)

// 上游把请求改派到别的模型时报实际用的模型（官方 CLI 的提示：账号被标记为可能有高风险的网络活动，这次请求改用了别的
// 模型）。官方 CLI（0.177.4 源码）从 HTTP 响应头、WebSocket 握手响应头的 openai-model，和事件里 response.headers 或
// 顶层 headers 的 openai-model、x-openai-model（值是字符串或字符串数组）读，和请求的模型不同（不分大小写）就提示。
// 真号的正常请求这几处都没有这个头。我们读响应头、握手响应头，和交出第一个事件之前收到的事件（WebSocket 上元数据事件
// 在 response.created 之前到）；HTTP 事件流里的不读。改派时上游在哪几处带未实抓核对。
//
// 真被换时把 openai-model 回给客户端（HTTP 的响应头；WebSocket 客户端收的是元数据事件），官方 CLI 自己提示用户。

// headerServedModel 是上游报实际模型的响应头。
const headerServedModel = "Openai-Model"

// eventModel 取事件里上游报的实际模型：response.headers 优先，其次顶层 headers（WebSocket 的元数据事件），照 CLI。
func eventModel(m []byte) string {
	for _, path := range []string{"response.headers", "headers"} {
		h := gjson.GetBytes(m, path)
		if !h.IsObject() {
			continue
		}
		var v string
		h.ForEach(func(k, val gjson.Result) bool {
			if n := k.String(); !strings.EqualFold(n, "openai-model") && !strings.EqualFold(n, "x-openai-model") {
				return true
			}
			if val.IsArray() {
				val = val.Get("0")
			}
			if val.Type == gjson.String {
				v = strings.TrimSpace(val.String())
			}
			return false
		})
		if v != "" {
			return v
		}
	}
	return ""
}

// rerouted 判断上游报的实际模型和请求的不同（没报的不算）。
func rerouted(served, requested string) bool {
	return served != "" && !strings.EqualFold(served, requested)
}
