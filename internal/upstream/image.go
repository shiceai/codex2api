package upstream

import (
	"encoding/json"

	"github.com/tidwall/gjson"
)

// ImageUsage 取 OpenAI Images 响应（生图、改图的 JSON）里的用量：输入分文字和图片（input_tokens_details 的
// text_tokens、image_tokens），读缓存的部分在 cached_tokens；输出是生成的图片。响应里没有 usage 时返回 nil。
// 响应体里有 base64 的图片，只取 usage 一段，不整体解析。
func ImageUsage(body []byte) *Usage {
	raw := gjson.GetBytes(body, "usage")
	if !raw.IsObject() {
		return nil
	}
	var v struct {
		InputTokens        int64 `json:"input_tokens"`
		InputTokensDetails *struct {
			ImageTokens  int64 `json:"image_tokens"`
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputTokens int64 `json:"output_tokens"`
	}
	if err := json.Unmarshal([]byte(raw.Raw), &v); err != nil {
		return nil
	}
	u := &Usage{InputTokens: v.InputTokens, OutputTokens: v.OutputTokens, Status: "completed"}
	if d := v.InputTokensDetails; d != nil {
		u.ImageTokens = min(max(d.ImageTokens, 0), u.InputTokens)
		u.CachedTokens = min(max(d.CachedTokens, 0), u.InputTokens)
	}
	return u
}
