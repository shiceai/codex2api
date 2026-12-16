package relay

import (
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 生图、改图的参数和结果（store.UsageImage）：从 OpenAI Images 的请求体和响应体里取，不含提示词和图片内容。

// imageParamMax 是记下的参数值的最大字符数：尺寸、质量这些都是短的取值，客户端乱填的长串截断，不撑大用量详情。
const imageParamMax = 32

// imageRequest 取生图、改图请求的参数，别的请求返回 nil。body 不是 JSON 时只有种类。
func imageRequest(op upstream.Op, body []byte) *store.UsageImage {
	if !op.Image() {
		return nil
	}
	im := &store.UsageImage{Op: store.ImageOpGeneration}
	if op == upstream.OpImageEdit {
		im.Op = store.ImageOpEdit
	}
	if !gjson.ValidBytes(body) {
		return im
	}
	req := gjson.ParseBytes(body)
	im.PromptChars = utf8.RuneCountInString(req.Get("prompt").String())
	im.Size, im.Quality = imageParam(req.Get("size")), imageParam(req.Get("quality"))
	im.Background, im.Format = imageParam(req.Get("background")), imageParam(req.Get("output_format"))
	im.N, im.Frames = imageCount(req.Get("n")), imageCount(req.Get("frame_count"))
	im.Inputs = int(req.Get("images.#").Int())
	im.Mask = req.Get("mask").Exists()
	return im
}

// imageResult 把上游的 Images 响应记进 im：返回的张数、图片（b64_json）解码后的总字节数，上游写的尺寸、质量、背景、格式。
func imageResult(im *store.UsageImage, body []byte) {
	if im == nil || !gjson.ValidBytes(body) {
		return
	}
	resp := gjson.ParseBytes(body)
	resp.Get("data").ForEach(func(_, d gjson.Result) bool {
		im.Returned++
		if b := d.Get("b64_json"); b.Type == gjson.String {
			n := len(b.Str)
			im.Bytes += int64(n*3/4 - min(strings.Count(b.Str[max(n-2, 0):], "="), 2))
		}
		return true
	})
	im.ServedSize, im.ServedQuality = imageParam(resp.Get("size")), imageParam(resp.Get("quality"))
	im.ServedBackground, im.ServedFormat = imageParam(resp.Get("background")), imageParam(resp.Get("output_format"))
}

// imageParam 是字符串参数去掉首尾空白、截到 imageParamMax 个字符；不是字符串时为空。
func imageParam(v gjson.Result) string {
	if v.Type != gjson.String {
		return ""
	}
	s := strings.TrimSpace(v.Str)
	if utf8.RuneCountInString(s) > imageParamMax {
		s = string([]rune(s)[:imageParamMax])
	}
	return s
}

// imageCount 是数字参数（张数、帧数），不是正数时为 0，过大的按 1000 记。
func imageCount(v gjson.Result) int {
	if v.Type != gjson.Number || v.Int() <= 0 {
		return 0
	}
	return int(min(v.Int(), 1000))
}
