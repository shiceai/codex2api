package server

import (
	"context"
	"log/slog"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert/videoread"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
)

// 视频读取（OpenAI Responses 的 video_read 工具，execution 为 client：调用方自己读视频，交回画面和音频）：上游没有这个
// 工具，请求转成两个函数工具的调用，结果转回规范的样子（见 videoread 包）。只在 Responses 入站（HTTP、WebSocket）。
// 历史里的视频调用由网关重写过，按补回推理的办法换回上游的原样（见 replay.go），上游能增量续接、提示缓存不断。

// convertVideoRead 在请求带着客户端读取的 video_read 工具（tools 是请求体顶层的 tools）时把 req.Body 转成函数调用，
// 返回把结果转回去的 Projector；不是这种请求时返回 nil。请求不合规范时返回 error（回 400）。
func (s *Service) convertVideoRead(ctx context.Context, req *relay.Request, tools gjson.Result) (*videoread.Projector, error) {
	if !videoread.Client(tools) {
		return nil, nil
	}
	info, _ := s.relay.ModelInfo(req.Model)
	audio := info.Accepts("audio")
	body, p, err := videoread.Convert(req.Body, videoread.Options{Audio: audio})
	if err != nil {
		return nil, err
	}
	req.Body = body
	slog.DebugContext(ctx, "视频读取：转成函数调用", "model", req.Model, "audio", audio, "bytes", len(body))
	return p, nil
}

// videoStreamer 把执行层的 Responses 事件转回规范的视频读取（见 videoread.Projector）后逐个发给客户端。
type videoStreamer struct {
	out *sseWriter
	p   *videoread.Projector
	id  string // 响应 ID，中途出错时补发的 response.failed 用
	err error
}

func (v *videoStreamer) Event(data []byte) {
	if v.id == "" {
		v.id = gjson.GetBytes(data, "response.id").String()
	}
	if ev := v.p.SSE(data); ev != nil && v.err == nil {
		_, v.err = v.out.Write(ev)
	}
}

func (v *videoStreamer) Finish() {}

func (v *videoStreamer) Error(status int, code, message string) {
	if v.err == nil {
		_, v.err = v.out.Write(openai.ResponseFailedEvent(v.id, status, code, message))
	}
}

func (v *videoStreamer) Err() error { return v.err }
