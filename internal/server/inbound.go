package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// 入站请求的公共部分：请求体上限、按入站接口判断错误格式、Key 的额度和模型限制、构造执行层请求、写执行层的错误。
// 入站接口有 OpenAI Responses（见 openai_responses.go）、Chat Completions（见 openai_chat.go）和 Anthropic Messages
// （见 anthropic_messages.go），后两种的请求经转换包转成 Responses（见 converted.go）；另有生图的 OpenAI Images
// （见 openai_images.go）。

// inboundBodyLimit 是入站请求体（解压后）的上限，64 MiB：经 HTTP 的 Codex 客户端每轮发完整对话，带截图的长对话会超过
// 官方 Messages 接口的 32 MB（线上见过 33 MiB 的 Codex Desktop 请求）；发往上游时续接只发新增的部分。超过时的错误见
// writeTooLarge，生成请求另记一条用量（见 recordTooLarge）。
const inboundBodyLimit = 64 << 20

// writeTooLarge 写请求体超过上限（inboundBodyLimit）的错误，返回状态码和消息（记用量用）：
//   - Anthropic 照官方回 413，错误类型 request_too_large；
//   - OpenAI 官方没定义这种错误，回 400 加错误代码 request_too_large：官方 Codex 客户端把 413 当意外状态退避重试、每次
//     重传整个请求体，400 不重试；new-api 默认也不对 400 换渠道重试。
func writeTooLarge(w http.ResponseWriter, r *http.Request) (int, string) {
	msg := fmt.Sprintf("request body exceeds %d MiB", inboundBodyLimit>>20)
	status := http.StatusBadRequest
	if inboundProtocol(r) == store.ProtocolAnthropic {
		status = http.StatusRequestEntityTooLarge
	}
	inboundErrorCode(w, r, status, msg, "request_too_large")
	return status, msg
}

// inboundProtocol 判断请求走的入站接口（store.ProtocolOpenAI 等）：
//   - /v1/chat/ 下的路径是 OpenAI Chat Completions，/v1/responses 是 OpenAI Responses，/v1/images/ 下的是 OpenAI
//     Images，/v1/messages 下的是 Anthropic；
//   - 其余路径（GET /v1/models 等共用的）带 anthropic-version 或 x-api-key 头（Anthropic SDK 每个请求都带）的
//     是 Anthropic，不带的是 OpenAI（OpenAI SDK 用 Authorization: Bearer）。
func inboundProtocol(r *http.Request) string {
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/v1/chat/"):
		return store.ProtocolOpenAI
	case strings.HasPrefix(p, "/v1/responses"):
		return store.ProtocolOpenAIResponses
	case strings.HasPrefix(p, "/v1/images/"):
		return store.ProtocolOpenAIImages
	case strings.HasPrefix(p, "/v1/messages"), r.Header.Get("anthropic-version") != "", r.Header.Get("x-api-key") != "":
		return store.ProtocolAnthropic
	}
	return store.ProtocolOpenAI
}

// inboundError 按入站接口的格式写错误（见 inboundProtocol）：Anthropic 的，或 OpenAI 的（Chat Completions、
// Responses 同一种）。
func inboundError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	inboundErrorCode(w, r, status, msg, "")
}

// inboundErrorCode 同 inboundError，OpenAI 格式另带上错误代码（code，为空时不带；Anthropic 格式没有这个字段）。
func inboundErrorCode(w http.ResponseWriter, r *http.Request, status int, msg, code string) {
	switch inboundProtocol(r) {
	case store.ProtocolAnthropic:
		writeJSON(w, status, anthropic.ErrorBody(status, msg))
	default:
		writeJSON(w, status, openai.ErrorBodyCode(status, msg, code))
	}
}

// modelNotAllowed 返回 Key 不允许使用该模型的 403。
func modelNotAllowed(w http.ResponseWriter, r *http.Request, model string) {
	inboundError(w, r, http.StatusForbidden, "model "+model+" is not allowed for this API key")
}

// quotaExceeded 检查 Key 本周期的 Token 是否已用完，用完时写回错误：每天、每月的周期返回 429 并带 Retry-After
// （到下个周期开始），总量用完返回 403（重试也没用，避免客户端反复重试）。被拒的请求记一条用量。
func (s *Service) quotaExceeded(w http.ResponseWriter, r *http.Request, req relay.Request, start time.Time) bool {
	key := apiKeyFromContext(r.Context())
	if key == nil {
		return false
	}
	status, msg, wait := s.keyQuota(key, time.Now())
	if status == 0 {
		return false
	}
	if wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	}
	s.relay.RecordRejected(r.Context(), req, start, status, relay.KindKeyQuota, msg)
	inboundError(w, r, status, msg)
	return true
}

// keyQuota 检查 Key 本周期的 Token 是否已用完：没用完时 status 为 0；用完时返回状态码、说明和到下个周期开始的时间
// （总量用完时为 0）。
func (s *Service) keyQuota(key *store.APIKey, now time.Time) (status int, msg string, wait time.Duration) {
	exceeded, resetAt := s.keys.QuotaExceeded(key, now)
	if !exceeded {
		return 0, "", 0
	}
	if resetAt.IsZero() {
		return http.StatusForbidden, "API key token quota exhausted", 0
	}
	return http.StatusTooManyRequests, "API key token quota exceeded for this " + key.TokenPeriod + ", resets at " +
		resetAt.Format(time.RFC3339), resetAt.Sub(now)
}

// inboundRequest 用入站请求的调用方和 Key 构造执行层请求（请求体另填）。requested 是客户端原来的模型名（记进用量、
// 回给客户端），接口按请求判断（见 inboundProtocol），会话标识取自请求头（见 clientSession）。
func inboundRequest(r *http.Request, requested string, stream bool) relay.Request {
	req := relay.Request{RequestModel: requested, Stream: stream, ClientIP: clientIP(r), UserAgent: r.UserAgent(),
		Protocol: inboundProtocol(r), Header: clientHeader(r)}
	req.Session, req.SessionSource = clientSession(r)
	if key := apiKeyFromContext(r.Context()); key != nil {
		req.APIKeyID = key.ID
		req.Groups = key.GroupIDs
		req.KeyLimits = relay.KeyLimits{Concurrency: key.MaxConcurrency, RPM: key.RPM}
	}
	return req
}

// clientHeader 返回交给上游适配的客户端请求头：去掉下游的鉴权头（API Key）和 Cookie，其余原样，转发哪些由适配定。
func clientHeader(r *http.Request) http.Header {
	h := r.Header.Clone()
	for _, k := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie"} {
		h.Del(k)
	}
	return h
}

// clientIP 返回调用方 IP：realIP 中间件已按可信反代的转发头改写了 RemoteAddr（见 clientip.go）。
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// writeRelayError 把生成失败按入站接口的格式写成错误响应：状态码、说明和 Retry-After 来自 relay 的类型化错误，
// 上游原始错误体不转发，请求本身的问题带上上游的错误代码。503 这类服务端问题的说明后面带上请求 ID，方便对照日志排查。
func writeRelayError(w http.ResponseWriter, r *http.Request, err error, model string, stream bool) {
	re, msg := relayFailure(r.Context(), err, model, stream)
	if re.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(re.RetryAfter.Seconds()))))
	}
	inboundErrorCode(w, r, re.Status, msg, re.UpstreamCode)
}

// relayFailure 返回生成失败的类型化错误（不是的按 503）和给客户端的说明，内部原因只进日志。
func relayFailure(ctx context.Context, err error, model string, stream bool) (*relay.Error, string) {
	var re *relay.Error
	if !errors.As(err, &re) {
		re = &relay.Error{Status: http.StatusServiceUnavailable, Code: "UNAVAILABLE", Message: "upstream is temporarily unavailable, retry later", Err: err}
	}
	slog.WarnContext(ctx, "生成请求失败", "model", model, "stream", stream,
		"status", re.Status, "retry_after", re.RetryAfter, "err", re.Err)
	msg := re.Message
	if re.Status >= 500 {
		msg += " (request id: " + logx.RequestID(ctx) + ")"
	}
	return re, msg
}

// startSSE 写 SSE 响应头和 200。
func startSSE(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
