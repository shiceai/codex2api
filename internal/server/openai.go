package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// OpenAI 入站：Chat Completions（/v1/chat/completions，见本文件）和 Responses（/v1/responses，见 openai_responses.go），
// 模型列表见 models.go。请求转成 Messages 交给执行层（选号、换号、会话粘性、用量记录等都复用），响应再转回 OpenAI 格式
// （转换见 internal/openai）。

// readInboundBody 读取 OpenAI 入站的请求体，失败时已写回 413 或 400；超过上限时另记一条用量。
func (s *Service) readInboundBody(w http.ResponseWriter, r *http.Request, start time.Time) ([]byte, bool) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		s.recordTooLarge(r, body, start, msg)
		inboundError(w, r, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	return body, true
}

// handleChatCompletions 处理 POST /v1/chat/completions。
func (s *Service) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, ok := s.readInboundBody(w, r, start)
	if !ok {
		return
	}
	in, err := openai.ParseRequest(body)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Dropped) > 0 {
		slog.DebugContext(r.Context(), "Chat Completions 请求里有上游不支持的内容，已去掉", "dropped", in.Dropped)
	}
	in.Messages.Model = s.resolveModel(in.Model)
	req := inboundRequest(r, in.Model, in.Stream)
	req.Messages = in.Messages
	withPromptCacheKey(&req, in.PromptCacheKey)
	s.generateConverted(w, r, req, start,
		func(raw []byte) ([]byte, error) { return openai.ConvertResponse(raw, in.Model) },
		func(out io.Writer) streamConverter { return openai.NewStreamer(out, in.Model, in.IncludeUsage) })
}

// withPromptCacheKey 没有会话头时用 prompt_cache_key 认对话：OpenAI 官方的缓存路由字段，同一个 key 的请求共享缓存
// （Codex 填会话 ID）。会话头优先。
func withPromptCacheKey(req *relay.Request, key string) {
	if req.Session == "" && key != "" {
		req.Session, req.SessionSource = key, store.SessionPromptCacheKey
	}
}

// generateConverted 检查 Key 的模型限制和额度后交给执行层，把返回的 Messages 响应转回入站接口的格式：非流式用 convert，
// 流式用 newStreamer 创建的转换器（补 ping 用 SSE 注释）。req.Messages.Model 是解析别名后的模型。
func (s *Service) generateConverted(w http.ResponseWriter, r *http.Request, req relay.Request, start time.Time,
	convert func(raw []byte) ([]byte, error), newStreamer func(out io.Writer) streamConverter) {
	model := req.Messages.Model
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
			relay.KindModelNotAllowed, "model "+model+" is not allowed for this API key")
		modelNotAllowed(w, r, model)
		return
	}
	if s.quotaExceeded(w, r, req, start) {
		return
	}
	resp, err := s.relay.Generate(r.Context(), req)
	if err != nil {
		writeRelayError(w, r, err, model, req.Stream)
		return
	}
	defer resp.Close()

	if !req.Stream {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "read upstream response: "+err.Error())
			return
		}
		out, err := convert(raw)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "invalid upstream response")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	out := newSSEWriter(w, commentPing)
	defer out.Close()
	convertStream(resp.Body, newStreamer(out))
}

// streamConverter 把执行层的 Messages 流式事件转成另一种入站接口的流式响应（openai.Streamer、openai.ResponsesStreamer）。
type streamConverter interface {
	// Chunk 处理一个事件（SSE data 的内容）。
	Chunk(data []byte)
	// Finish 在流正常结束时调用。
	Finish()
	// Error 在流中途出错时调用（状态码已经发出去了，写一个错误事件）。
	Error(status int, message string)
	// Err 返回写客户端时的错误（客户端断开等）。
	Err() error
}

// convertStream 逐行读执行层的 SSE，把每个 data 交给转换器；读完调 Finish，上游中途出错（太久没数据被断开、
// 推来错误帧）时调 Error。客户端断开后不再读。
func convertStream(body io.Reader, st streamConverter) {
	br := bufio.NewReaderSize(body, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data: ")); ok {
			st.Chunk(data)
		}
		if st.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			st.Finish()
		} else if re := relay.StreamFailure(err); re != nil {
			st.Error(re.Status, re.Message)
		}
		return
	}
}
