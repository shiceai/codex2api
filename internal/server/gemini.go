package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/gemini"
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/relay"
)

// Gemini 入站：POST /v1beta/models/{模型}:{方法}（/v1 同样可用），方法有 generateContent、streamGenerateContent（SSE）、
// countTokens；模型列表见 models.go。请求转成 Messages 交给执行层（选号、换号、会话粘性、用量记录等都复用），响应
// 再转回 Gemini 格式（转换见 internal/gemini）。

// handleModelAction 解析 {模型}:{方法} 并分派。
func (s *Service) handleModelAction(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	path := strings.TrimPrefix(modelPath(r), "models/")
	i := strings.LastIndex(path, ":")
	if i <= 0 {
		inboundError(w, r, http.StatusBadRequest, "expected models/{model}:{method}")
		return
	}
	model, method := path[:i], path[i+1:]
	switch method {
	case "generateContent", "streamGenerateContent":
		s.handleGeminiGenerate(w, r, model, method == "streamGenerateContent", start)
	case "countTokens":
		s.handleGeminiCountTokens(w, r, model)
	default:
		inboundError(w, r, http.StatusBadRequest, "unsupported method: "+method)
	}
}

// readGeminiBody 读取 Gemini 入站的请求体，失败时已写回 413 或 400。生成请求（req 不为 nil）超过上限时另记一条用量。
func (s *Service) readGeminiBody(w http.ResponseWriter, r *http.Request, req *relay.Request, start time.Time) ([]byte, bool) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		if req != nil {
			s.recordTooLargeRequest(r, *req, start, msg)
		}
		inboundError(w, r, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	return body, true
}

// handleGeminiGenerate 处理 generateContent 和 streamGenerateContent（不管 alt 参数，都按 SSE 返回）。
func (s *Service) handleGeminiGenerate(w http.ResponseWriter, r *http.Request, model string, stream bool, start time.Time) {
	req := inboundRequest(r, model, stream)
	body, ok := s.readGeminiBody(w, r, &req, start)
	if !ok {
		return
	}
	in, err := gemini.ParseRequest(body, model, stream)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Dropped) > 0 {
		slog.DebugContext(r.Context(), "Gemini 请求里有上游不支持的内容，已去掉", "dropped", in.Dropped)
	}
	in.Messages.Model = s.resolveModel(model)
	req.Messages = in.Messages
	s.generateConverted(w, r, req, start,
		func(raw []byte) ([]byte, error) { return gemini.ConvertResponse(raw, in) },
		func(out io.Writer) streamConverter { return gemini.NewStreamer(out, in) })
}

// handleGeminiCountTokens 处理 countTokens：本地估算（上游没有计数接口），同 Messages 的 count_tokens。
func (s *Service) handleGeminiCountTokens(w http.ResponseWriter, r *http.Request, model string) {
	body, ok := s.readGeminiBody(w, r, nil, time.Now())
	if !ok {
		return
	}
	in, err := gemini.ParseCountTokens(body, model)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	in.Model = s.resolveModel(model)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), in.Model) {
		modelNotAllowed(w, r, in.Model)
		return
	}
	n, err := kiro.CountTokens(in)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"totalTokens": n})
}
