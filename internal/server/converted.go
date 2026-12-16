package server

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/relay"
)

// 要转换的入站接口（Chat Completions、Anthropic Messages）的公共部分：请求已由转换包转成 Responses，这里检查 Key 后
// 交给执行层，再把执行层返回的 Responses 结果转回入站接口的格式。

// anthropicPing 是 Messages 流式响应里的 ping 事件。
var anthropicPing = []byte("event: ping\ndata: {\"type\": \"ping\"}\n\n")

// streamConverter 把执行层的 Responses 流式事件转成入站接口的流式响应（chat2responses.Streamer 等）。
type streamConverter interface {
	// Event 处理一个事件（SSE data 的内容）。
	Event(data []byte)
	// Finish 在流正常结束时调用。
	Finish()
	// Error 在流中途出错时调用（状态码已经发出去了，写一个错误事件）；code 是上游给的错误代码（见
	// relay.Error.UpstreamCode），没有时为空。
	Error(status int, code, message string)
	// Err 返回写客户端时的错误（客户端断开等）。
	Err() error
}

// generateConverted 没有会话标识时按内容认对话（见 withContentAffinity），检查 Key 的模型限制和额度后交给执行层，把返回的 Responses 结果转回入站接口的格式：非流式用
// convertFinal 转响应对象，流式用 newStreamer 创建的转换器，上游太久没数据时补 ping。图片模型回 400（见 imageOnly）。
// 历史里认得出的回复换回上游的原始输出，完整返回的回复记下来给下一轮用（见 replay.go）。
func (s *Service) generateConverted(w http.ResponseWriter, r *http.Request, req relay.Request, start time.Time,
	convertFinal func(raw []byte) ([]byte, error), newStreamer func(out io.Writer) streamConverter, ping []byte) {
	if msg := s.imageOnly(req.Model); msg != "" {
		inboundError(w, r, http.StatusBadRequest, msg)
		return
	}
	withContentAffinity(&req)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), req.Model) {
		s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
			relay.KindModelNotAllowed, "model "+req.Model+" is not allowed for this API key")
		modelNotAllowed(w, r, req.Model)
		return
	}
	if s.quotaExceeded(w, r, req, start) {
		return
	}
	end, remember := s.replay.apply(&req)
	resp, err := s.relay.Generate(r.Context(), req)
	if err != nil {
		writeRelayError(w, r, err, req.Model, req.Stream)
		return
	}
	defer resp.Close()

	if !req.Stream {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "read upstream response: "+err.Error())
			return
		}
		out, err := convertFinal(raw)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "invalid upstream response")
			return
		}
		if items, ok := convert.OutputOf(string(raw)); ok && remember {
			s.replay.remember(req.APIKeyID, end, items)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	out := newSSEWriter(w, ping)
	defer out.Close()
	var output convert.Output
	convertStream(resp.Body, outputTap{newStreamer(out), &output})
	if items, ok := output.Items(); ok && remember {
		s.replay.remember(req.APIKeyID, end, items)
	}
}

// outputTap 把流式事件另交给 output 收集上游的原始输出（补回推理用）。
type outputTap struct {
	streamConverter
	output *convert.Output
}

func (t outputTap) Event(data []byte) {
	t.output.Event(data)
	t.streamConverter.Event(data)
}

// convertStream 逐行读执行层的 SSE，把每个 data 交给转换器；读完调 Finish，上游中途出错（太久没数据被断开、推来错误
// 事件、流不完整）时调 Error。客户端断开后不再读。
func convertStream(body io.Reader, st streamConverter) {
	br := bufio.NewReaderSize(body, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:")); ok {
			st.Event(bytes.TrimLeft(data, " "))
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
			st.Error(re.Status, re.UpstreamCode, re.Message)
		}
		return
	}
}
