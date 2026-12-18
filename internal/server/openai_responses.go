package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// OpenAI Responses 入站：POST /v1/responses（Codex 等）。Responses 是中间格式，请求体原样交给执行层（只把模型不支持的
// 推理强度换成支持的一档），这里只取出模型、是否流式、推理强度和会话标识（prompt_cache_key）；响应（非流式的响应
// 对象、流式的事件）原样转发。带客户端读取的视频（video_read）时请求和结果另外转换，见 videoread.go。
// 怎么改写成上游要的请求由上游适配决定。

// readInboundBody 读取入站请求体，失败时已写回 413 或 400；超过上限时另记一条用量。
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

// recordTooLarge 给超过上限的生成请求记一条用量，用量页能看到，不用翻日志。请求体没读完，模型和是否流式从读到的部分里
// 尽量取（这两个字段排在大段内容后面时取不到）。大小取 Content-Length（分块上传时没有），写在说明里。
func (s *Service) recordTooLarge(r *http.Request, partial []byte, start time.Time, msg string) {
	req := inboundRequest(r, gjson.GetBytes(partial, "model").String(), gjson.GetBytes(partial, "stream").Bool())
	if r.ContentLength > 0 {
		msg += fmt.Sprintf(" (%.1f MiB)", float64(r.ContentLength)/(1<<20))
	}
	s.relay.RecordRejected(r.Context(), req, start, http.StatusRequestEntityTooLarge, relay.KindRequestTooLarge, msg)
}

// withPromptCacheKey 没有会话头时用 prompt_cache_key 认对话：OpenAI 官方的缓存路由字段，同一个 key 的请求共享缓存
// （Codex 填会话 ID）。会话头优先。
func withPromptCacheKey(req *relay.Request, key string) {
	if req.Session == "" && key != "" {
		req.Session, req.SessionSource = key, store.SessionPromptCacheKey
	}
}

// withServiceTier 记下请求体（已转成 Responses）里的服务档位，按它计价。
func withServiceTier(req *relay.Request) {
	req.ServiceTier = relay.NormalizeServiceTier(gjson.GetBytes(req.Body, "service_tier").String())
}

// responsesFields 是入站要用的 Responses 请求体顶层字段。
var responsesFields = []string{"model", "stream", "reasoning", "service_tier", "prompt_cache_key", "client_metadata", "tools"}

// topLevel 一次读出对象 obj 顶层的 keys 字段，没有的为零值；同名的取第一个（同 gjson 的 Get）。请求体可能有几 MB
// （对话历史在 input 里），逐个 Get 每次都要从头跳过对话历史。
func topLevel(obj gjson.Result, keys []string) map[string]gjson.Result {
	out := make(map[string]gjson.Result, len(keys))
	obj.ForEach(func(k, v gjson.Result) bool {
		if name := k.String(); slices.Contains(keys, name) {
			if _, seen := out[name]; !seen {
				out[name] = v
			}
		}
		return len(out) < len(keys)
	})
	return out
}

// responsesEfforts 是 Responses 入站认得的推理强度，从低到高；ultra 这类特殊档位不在里面，原样交给上游。
var responsesEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// supportedEffort 把请求体里的推理强度（reasoning 是顶层的 reasoning 字段）换成模型支持的一档（按模型目录里的档位，
// 见 convert.SupportedEffort），返回请求体和换后的推理强度。
func (s *Service) supportedEffort(ctx context.Context, body []byte, reasoning gjson.Result, model string) ([]byte, string) {
	effort := reasoning.Get("effort")
	info, _ := s.relay.ModelInfo(model)
	out, to := replaceEffort(body, effort, convert.SupportedEffort(effort.String(), responsesEfforts, info.Efforts))
	if to != effort.String() {
		slog.DebugContext(ctx, "模型不支持这一档推理强度，换成支持的一档", "model", model, "from", effort.String(), "to", to)
	}
	return out, to
}

// replaceEffort 把 body 里的 effort（gjson 从 body 取出的字符串值）换成 to，只改这个值，请求体其他部分不动；
// to 和原值相同、effort 不是字符串或位置对不上时原样返回。to 只会是 responsesEfforts 里的档位，不用转义。
func replaceEffort(body []byte, effort gjson.Result, to string) ([]byte, string) {
	from := effort.String()
	end := effort.Index + len(effort.Raw)
	if to == from || effort.Type != gjson.String || effort.Index <= 0 || end > len(body) ||
		string(body[effort.Index:end]) != effort.Raw {
		return body, from
	}
	out := make([]byte, 0, len(body)-len(effort.Raw)+len(to)+2)
	out = append(out, body[:effort.Index]...)
	out = append(append(append(out, '"'), to...), '"')
	return append(out, body[end:]...), to
}

// handleResponses 处理 POST /v1/responses。
func (s *Service) handleResponses(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, ok := s.readInboundBody(w, r, start)
	if !ok {
		return
	}
	in := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !in.IsObject() {
		inboundError(w, r, http.StatusBadRequest, "request body must be a JSON object")
		return
	}
	f := topLevel(in, responsesFields)
	requested := strings.TrimSpace(f["model"].String())
	if requested == "" {
		inboundError(w, r, http.StatusBadRequest, "model: field required")
		return
	}
	stream := f["stream"].Bool()
	model := s.resolveModel(requested)
	if msg := s.imageOnly(model); msg != "" {
		inboundError(w, r, http.StatusBadRequest, msg)
		return
	}
	req := inboundRequest(r, requested, stream)
	req.Model = model
	req.Body, req.Reasoning = s.supportedEffort(r.Context(), body, f["reasoning"], model)
	video, err := s.convertVideoRead(r.Context(), &req, f["tools"])
	if err != nil {
		inboundError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	req.ServiceTier = relay.NormalizeServiceTier(f["service_tier"].String())
	withPromptCacheKey(&req, f["prompt_cache_key"].String())
	withCodexThread(&req, r.Header, f["client_metadata"])
	withContentAffinity(&req)
	if !keyAllowsModel(apiKeyFromContext(r.Context()), model) {
		s.relay.RecordRejected(r.Context(), req, start, http.StatusForbidden,
			relay.KindModelNotAllowed, "model "+model+" is not allowed for this API key")
		modelNotAllowed(w, r, model)
		return
	}
	if s.quotaExceeded(w, r, req, start) {
		return
	}
	var end convert.Digest
	remember := false
	if video != nil {
		end, remember = s.replay.apply(&req)
	}
	resp, err := s.relay.Generate(r.Context(), req)
	if err != nil {
		writeRelayError(w, r, err, model, stream)
		return
	}
	defer resp.Close()
	// 上游要客户端带回来的会话状态等（适配挑出的），Responses 客户端才认，其他入站不带。
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	switch {
	case video != nil && !stream:
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			inboundError(w, r, http.StatusBadGateway, "read upstream response: "+err.Error())
			return
		}
		if items, ok := convert.OutputOf(string(raw)); ok && remember {
			s.replay.remember(req.APIKeyID, end, items)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(video.Response(raw))
	case video != nil:
		out := newSSEWriter(w, commentPing)
		defer out.Close()
		var output convert.Output
		convertStream(resp.Body, outputTap{&videoStreamer{out: out, p: video}, &output})
		if items, ok := output.Items(); ok && remember {
			s.replay.remember(req.APIKeyID, end, items)
		}
	case !stream:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, resp.Body)
	default:
		streamResponses(w, resp.Body)
	}
}

// streamResponses 把执行层的 Responses 事件逐块转发给客户端，每块立即 flush，上游太久没数据时补 ping 注释（见
// sseWriter）；上游中途出错（太久没数据被断开、推来错误事件、连接断开）时状态码已经发出去了，补一个 response.failed
// 事件，客户端据此知道回复不完整。
func streamResponses(w http.ResponseWriter, body io.Reader) {
	out := newSSEWriter(w, commentPing)
	defer out.Close()
	buf := make([]byte, 32<<10)
	id := ""
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if id == "" {
				id = openai.ResponseID(buf[:n])
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if re := relay.StreamFailure(err); re != nil {
				_, _ = out.Write(openai.ResponseFailedEvent(id, re.Status, re.UpstreamCode, re.Message))
			}
			return
		}
	}
}
