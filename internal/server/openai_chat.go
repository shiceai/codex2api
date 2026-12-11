package server

import (
	"io"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/convert/chat2responses"
)

// OpenAI Chat Completions 入站：POST /v1/chat/completions。请求转成 Responses（见 convert/chat2responses）交给执行层，
// 结果转回 Chat Completions。请求头没有会话标识时用请求体的 prompt_cache_key 认对话。

// handleChatCompletions 处理 POST /v1/chat/completions。
func (s *Service) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, ok := s.readInboundBody(w, r, start)
	if !ok {
		return
	}
	session, _ := clientSession(r)
	c, err := chat2responses.ConvertRequest(body, chat2responses.Options{PromptCacheKey: session})
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	req := inboundRequest(r, c.Model, c.Stream)
	req.Body, req.Model, req.Reasoning = c.Body, s.resolveModel(c.Model), c.Effort
	withServiceTier(&req)
	withPromptCacheKey(&req, c.PromptCacheKey)
	s.generateConverted(w, r, req, start,
		func(raw []byte) ([]byte, error) { return chat2responses.ConvertResponse(raw, c.Model) },
		func(out io.Writer) streamConverter { return chat2responses.NewStreamer(out, c.Model, c.IncludeUsage) },
		commentPing)
}
