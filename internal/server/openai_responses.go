package server

import (
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/openai"
)

// OpenAI Responses 入站：POST /v1/responses（Codex 等）。只做无状态的部分，不存响应（见 internal/openai 的
// ParseResponsesRequest）；错误格式同 Chat Completions。

// handleResponses 处理 POST /v1/responses。
func (s *Service) handleResponses(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, ok := s.readInboundBody(w, r, start)
	if !ok {
		return
	}
	in, err := openai.ParseResponsesRequest(body)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Dropped) > 0 {
		// Codex 每个请求都带 web_search 等内置工具，记 debug，不刷屏。
		slog.DebugContext(r.Context(), "Responses 请求里有上游不支持的内容，已去掉", "dropped", in.Dropped)
	}
	in.Messages.Model = s.resolveModel(in.Model)
	req := inboundRequest(r, in.Model, in.Stream)
	req.Messages = in.Messages
	withPromptCacheKey(&req, in.PromptCacheKey)
	s.generateConverted(w, r, req, start,
		func(raw []byte) ([]byte, error) { return openai.ConvertResponsesResponse(raw, in) },
		func(out io.Writer) streamConverter { return openai.NewResponsesStreamer(out, in) })
}
