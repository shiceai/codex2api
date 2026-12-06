package server

import (
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/anthropic"
	"github.com/shiceai/codex2api/internal/gemini"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// 入站请求的公共部分：请求体上限、按入站接口判断错误格式、Key 的额度和模型限制、构造执行层请求、写执行层的错误。
// 入站接口有 Anthropic Messages（见 anthropic.go）、OpenAI Chat Completions 和 Responses（见 openai.go）、Gemini（见 gemini.go）。

// inboundBodyLimit 是入站请求体的上限，和官方 Messages 接口一样是 32 MB（这里按 MiB，不比官方严）。超过的回 413，
// 生成请求另记一条用量（见 recordTooLarge）。
const inboundBodyLimit = 32 << 20

// inboundProtocol 判断请求走的入站接口（store.ProtocolOpenAI 等）：
//   - /v1/chat/ 下的路径是 OpenAI Chat Completions，/v1/responses 是 OpenAI Responses，/v1/messages 下的是 Anthropic；
//     /v1beta 下的，和 /v1/models/{模型}:{方法} 是 Gemini；
//   - 其余路径（GET /v1/models 等共用的）带 anthropic-version 或 x-api-key 头（Anthropic SDK 每个请求都带）的
//     是 Anthropic，带 x-goog-api-key 头或 ?key= 的（Gemini 的 Key 写法）是 Gemini，都不带的是 OpenAI（OpenAI SDK 用
//     Authorization: Bearer）。
func inboundProtocol(r *http.Request) string {
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/v1/chat/"):
		return store.ProtocolOpenAI
	case strings.HasPrefix(p, "/v1/responses"):
		return store.ProtocolOpenAIResponses
	case strings.HasPrefix(p, "/v1beta/"), p == "/v1beta", strings.HasPrefix(p, "/v1/models/") && strings.Contains(p, ":"):
		return store.ProtocolGemini
	case strings.HasPrefix(p, "/v1/messages"), r.Header.Get("anthropic-version") != "", r.Header.Get("x-api-key") != "":
		return store.ProtocolAnthropic
	case r.Header.Get("x-goog-api-key") != "", r.URL.Query().Has("key"):
		return store.ProtocolGemini
	}
	return store.ProtocolOpenAI
}

// inboundError 按入站接口的格式写错误（见 inboundProtocol）：Anthropic 的、Gemini 的，或 OpenAI 的（Chat Completions、
// Responses 同一种）。
func inboundError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	switch inboundProtocol(r) {
	case store.ProtocolAnthropic:
		writeJSON(w, status, anthropic.ErrorBody(status, msg))
	case store.ProtocolGemini:
		writeJSON(w, status, gemini.ErrorBody(status, msg))
	default:
		writeJSON(w, status, openai.ErrorBody(status, msg))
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
	now := time.Now()
	exceeded, resetAt := s.keys.QuotaExceeded(key, now)
	if !exceeded {
		return false
	}
	status, msg := http.StatusForbidden, "API key token quota exhausted"
	if !resetAt.IsZero() {
		status = http.StatusTooManyRequests
		msg = "API key token quota exceeded for this " + key.TokenPeriod + ", resets at " + resetAt.Format(time.RFC3339)
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(resetAt.Sub(now).Seconds()))))
	}
	s.relay.RecordRejected(r.Context(), req, start, status, relay.KindKeyQuota, msg)
	inboundError(w, r, status, msg)
	return true
}

// inboundRequest 用入站请求的调用方和 Key 构造执行层请求（请求体另填）。requested 是客户端原来的模型名（记进用量、
// 回给客户端），接口按请求判断（见 inboundProtocol），会话标识取自请求头（见 clientSession）。
func inboundRequest(r *http.Request, requested string, stream bool) relay.Request {
	req := relay.Request{RequestModel: requested, Stream: stream, ClientIP: clientIP(r), UserAgent: r.UserAgent(),
		Protocol: inboundProtocol(r)}
	req.Session, req.SessionSource = clientSession(r)
	if key := apiKeyFromContext(r.Context()); key != nil {
		req.APIKeyID = key.ID
		req.Groups = key.GroupIDs
	}
	return req
}

// clientIP 返回调用方 IP：realIP 中间件已按可信反代的转发头改写了 RemoteAddr（见 clientip.go）。
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// writeRelayError 把生成失败按入站接口的格式写成错误响应：状态码、说明和 Retry-After 来自 relay 的类型化错误，
// 上游原始错误体不转发。503 这类服务端问题的说明后面带上请求 ID，方便对照日志排查。
func writeRelayError(w http.ResponseWriter, r *http.Request, err error, model string, stream bool) {
	var re *relay.Error
	if !errors.As(err, &re) {
		re = &relay.Error{Status: http.StatusServiceUnavailable, Code: "UNAVAILABLE", Message: "upstream is temporarily unavailable, retry later", Err: err}
	}
	// 内部原因只进日志。
	slog.WarnContext(r.Context(), "生成请求失败", "model", model, "stream", stream,
		"status", re.Status, "retry_after", re.RetryAfter, "err", re.Err)
	if re.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(re.RetryAfter.Seconds()))))
	}
	msg := re.Message
	if re.Status >= 500 {
		msg += " (request id: " + logx.RequestID(r.Context()) + ")"
	}
	inboundError(w, r, re.Status, msg)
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
