package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/relay"
)

// Anthropic Messages 入站：/v1/messages、/v1/messages/count_tokens（模型列表见 models.go）。请求交给执行层（选号、换号、
// 会话粘性、用量记录），执行层返回的已经是 Messages 格式（转换见 internal/kiro），原样转发。

// readMessagesRequest 读取并解析 Messages 请求体，失败时已写回 413 或 400。record 为真（生成请求）时，超过上限的
// 也记一条用量（见 recordTooLarge）；计数请求不记。
func (s *Service) readMessagesRequest(w http.ResponseWriter, r *http.Request, start time.Time, record bool) (*kiro.MessagesRequest, bool) {
	body, err := readRequestBody(w, r, inboundBodyLimit)
	switch {
	case errors.Is(err, errBodyTooLarge):
		msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
		if record {
			s.recordTooLarge(r, body, start, msg)
		}
		inboundError(w, r, http.StatusRequestEntityTooLarge, msg)
		return nil, false
	case err != nil:
		inboundError(w, r, http.StatusBadRequest, "read body: "+err.Error())
		return nil, false
	}
	req, err := kiro.ParseMessagesRequest(body)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if strings.TrimSpace(req.Model) == "" {
		inboundError(w, r, http.StatusBadRequest, "model: field required")
		return nil, false
	}
	return req, true
}

// recordTooLarge 给超过上限的生成请求记一条用量，用量页能看到，不用翻日志。请求体没读完，模型和是否流式从读到的部分里
// 尽量取（这两个字段排在大段内容后面时取不到）。
func (s *Service) recordTooLarge(r *http.Request, partial []byte, start time.Time, msg string) {
	s.recordTooLargeRequest(r, inboundRequest(r, gjson.GetBytes(partial, "model").String(), gjson.GetBytes(partial, "stream").Bool()), start, msg)
}

// recordTooLargeRequest 给请求体超过上限的生成请求记一条用量（Gemini 的模型和是否流式取自路径），大小取 Content-Length
// （分块上传时没有），写在说明里。
func (s *Service) recordTooLargeRequest(r *http.Request, req relay.Request, start time.Time, msg string) {
	if r.ContentLength > 0 {
		msg += fmt.Sprintf(" (%.1f MiB)", float64(r.ContentLength)/(1<<20))
	}
	s.relay.RecordRejected(r.Context(), req, start, http.StatusRequestEntityTooLarge, relay.KindRequestTooLarge, msg)
}

// handleMessages 处理 POST /v1/messages。
func (s *Service) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	in, ok := s.readMessagesRequest(w, r, start, true)
	if !ok {
		return
	}
	requested := in.Model
	model := s.resolveModel(requested)
	in.Model = model
	req := inboundRequest(r, requested, in.Stream)
	req.Messages = in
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
		writeRelayError(w, r, err, model, in.Stream)
		return
	}
	defer resp.Close()

	if !in.Stream {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	streamMessages(w, resp.Body)
}

// streamMessages 把执行层的 SSE 逐块转发给客户端，每块立即 flush，上游太久没数据时补 ping（见 sseWriter）；
// 上游中途出错（太久没数据被断开、推来错误帧）时状态码已经发出去了，补一个 Messages 的 error 事件。
func streamMessages(w http.ResponseWriter, body io.Reader) {
	out := newSSEWriter(w, anthropicPing)
	defer out.Close()
	buf := make([]byte, 16<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if re := relay.StreamFailure(err); re != nil {
				raw, _ := json.Marshal(anthropic.ErrorBody(re.Status, re.Message))
				_, _ = out.Write(fmt.Appendf(nil, "event: error\ndata: %s\n\n", raw))
			}
			return
		}
	}
}

// handleMessagesCountTokens 处理 POST /v1/messages/count_tokens：本地估算（上游没有计数接口），按发给上游的转换规则数文字。
func (s *Service) handleMessagesCountTokens(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readMessagesRequest(w, r, time.Now(), false)
	if !ok {
		return
	}
	model := s.resolveModel(in.Model)
	in.Model = model
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		modelNotAllowed(w, r, model)
		return
	}
	n, err := kiro.CountTokens(in)
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": n})
}
