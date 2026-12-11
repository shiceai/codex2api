package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert/anthropic2responses"
)

// Anthropic Messages 入站：POST /v1/messages、/v1/messages/count_tokens（模型列表见 models.go）。请求转成 Responses
// （见 convert/anthropic2responses）交给执行层，结果转回 Messages。请求头里的会话标识（Claude Code 的会话头等）
// 同时做上游的缓存路由键。

// handleMessages 处理 POST /v1/messages。
func (s *Service) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, ok := s.readInboundBody(w, r, start)
	if !ok {
		return
	}
	session, _ := clientSession(r)
	// 客户端要的推理强度按目标模型支持的档位换，档位来自号池里的模型目录（目录还没有这个模型时不换）
	model := s.resolveModel(strings.TrimSpace(gjson.GetBytes(body, "model").String()))
	info, _ := s.relay.ModelInfo(model)
	c, err := anthropic2responses.ConvertRequest(body, anthropic2responses.Options{PromptCacheKey: session, Efforts: info.Efforts})
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if len(c.Skipped) > 0 {
		slog.DebugContext(r.Context(), "Messages 请求里有上游没有对应的内容，已去掉", "skipped", c.Skipped)
	}
	req := inboundRequest(r, c.Model, c.Stream)
	req.Body, req.Model, req.Reasoning = c.Body, model, c.Effort
	withServiceTier(&req)
	s.generateConverted(w, r, req, start, c.ConvertResponse,
		func(out io.Writer) streamConverter { return c.NewStreamer(out) }, anthropicPing)
}

// handleMessagesCountTokens 处理 POST /v1/messages/count_tokens：本地估算（上游没有计数接口），按发给上游的转换规则
// 数文字。不经执行层，不记用量。
func (s *Service) handleMessagesCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		inboundError(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20))
		return
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	model := s.resolveModel(strings.TrimSpace(gjson.GetBytes(body, "model").String()))
	if model != "" && !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, r, model)
		return
	}
	n, err := anthropic2responses.CountTokens(body)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": n})
}
