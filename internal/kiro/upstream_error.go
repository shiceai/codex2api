package kiro

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrorKind 是上游错误的分类。账号怎么处理、请求要不要换号由执行层按分类决定。
// 名字和 agy2api 的同名分类含义一致；判断规则按 reason 和错误文案（未实抓核对）。
type ErrorKind string

const (
	KindUnauthorized ErrorKind = "unauthorized" // Key 无效或失效（"The bearer token included in the request is invalid"、401）
	// KindTOSViolation：账号被停用（reason TEMPORARILY_SUSPENDED，或 403 带 "suspended" 和 "locked your account"），
	// 要人工联系客服，不会自己恢复。沿用 agy2api 的分类名，执行层同样停用账号、发告警。
	KindTOSViolation ErrorKind = "tos_violation"
	// KindVersionUnsupported：上游认为声明的 Kiro 版本太旧（403 FEATURE_NOT_SUPPORTED），换成官方最新版本号再试。
	KindVersionUnsupported ErrorKind = "version_unsupported"
	KindForbidden          ErrorKind = "forbidden"       // 其它 403
	KindQuotaExhausted     ErrorKind = "quota_exhausted" // 本计费周期的额度用完（MONTHLY_REQUEST_COUNT、OVERAGE_REQUEST_LIMIT_EXCEEDED）
	KindRateLimit          ErrorKind = "rate_limit"      // 账号级限流（USER_REQUEST_RATE_EXCEEDED 等），换号
	KindModelCapacity      ErrorKind = "model_capacity"  // 其它 429（如 INSUFFICIENT_MODEL_CAPACITY），和账号无关
	KindServerError        ErrorKind = "server_error"    // 5xx、408
	KindClientError        ErrorKind = "client_error"    // 其它 4xx，以及请求本身有问题的 5xx（工具调用配对等）
)

// UpstreamError 是对一个上游错误的分类结果：HTTP 非 2xx 响应，或流里的 error、exception 帧。
type UpstreamError struct {
	Status int
	Kind   ErrorKind
	// Reason 是正文里的 reason（如 MONTHLY_REQUEST_COUNT），没有时为空。
	Reason string
	// Type 是 AWS 的错误类型（正文 __type 或 X-Amzn-Errortype 头，去掉命名空间，如 ThrottlingException）。
	Type string
	// Message 是错误说明，去掉了上游的内部前缀（见 cleanMessage），截断到 messageLimit 个字符。
	Message string
	// ResetAt 是 Retry-After 头给出的恢复时间，没给或已过时为零值。
	ResetAt time.Time
	// Raw 是上游错误的原文，截到 rawLimit 字节，记进失败请求的详情供排查，不发给客户端。
	Raw string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("kiro: upstream HTTP %d %s %s %s: %s", e.Status, e.Kind, e.Type, e.Reason, e.Message)
}

// StreamError 是上游在流中途推来的错误：HTTP 状态已经是 200，错误以 error 或 exception 帧给出。
// 读流式响应体时作为 error 返回，之后的读取都返回它。
type StreamError struct {
	UpstreamError
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("kiro: upstream error frame in stream: HTTP %d %s %s %s: %s", e.Status, e.Kind, e.Type, e.Reason, e.Message)
}

const (
	messageLimit = 500
	rawLimit     = 8 << 10
)

// 原因码（未实抓核对）。
var (
	quotaReasons     = []string{"MONTHLY_REQUEST_COUNT", "OVERAGE_REQUEST_LIMIT_EXCEEDED"}
	rateLimitReasons = []string{"USER_REQUEST_RATE_EXCEEDED", "CREDIT_CONSUMPTION_RATE_EXCEEDED", "SERVICE_REQUEST_RATE_EXCEEDED"}
	clientReasons    = []string{"TOOL_USE_RESULT_MISMATCH", "TOOL_SCHEMA_INVALID"}
)

// ClassifyError 把上游错误（状态码、响应头、正文）分类。now 用于换算 Retry-After。
func ClassifyError(status int, header http.Header, raw []byte, now time.Time) UpstreamError {
	e := UpstreamError{Status: status, Raw: truncateBytes(raw, rawLimit)}
	var body struct {
		Type    string `json:"__type"`
		Message string `json:"message"`
		Msg2    string `json:"Message"`
		Reason  string `json:"reason"`
		Error   struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	e.Reason = firstNonEmpty(body.Reason, body.Error.Reason)
	e.Message = truncateRunes(cleanMessage(firstNonEmpty(body.Message, body.Msg2, body.Error.Message, strings.TrimSpace(string(raw)))), messageLimit)
	e.Type = awsErrorType(firstNonEmpty(body.Type, header.Get("X-Amzn-Errortype")))
	if d, ok := retryAfter(header, now); ok {
		e.ResetAt = now.Add(d)
	}
	e.Kind = classify(status, e.Reason, e.Type, e.Message, string(raw))
	return e
}

// 上游把模型返回的错误包在这两段前缀里（如 "Bedrock error message: The model returned the following errors: Could not process
// image"，2026-12 实测的图片错误）。去掉后和官方 API 的措辞一致，也不暴露上游的实现；原文仍在 Raw 里。
var messagePrefixes = []string{"Bedrock error message: ", "The model returned the following errors: "}

// cleanMessage 依次去掉 messagePrefixes 里的前缀；去掉后为空时保留原文。
func cleanMessage(s string) string {
	out := s
	for _, p := range messagePrefixes {
		out = strings.TrimPrefix(out, p)
	}
	if strings.TrimSpace(out) == "" {
		return s
	}
	return out
}

func classify(status int, reason, typ, message, raw string) ErrorKind {
	lowerMsg := strings.ToLower(message)
	lowerRaw := strings.ToLower(raw)
	switch {
	case contains(clientReasons, reason) || strings.Contains(raw, "Expected toolResult blocks"):
		// 请求本身有问题：上游即使回 5xx，重试也不会成功。
		return KindClientError
	case contains(quotaReasons, reason):
		return KindQuotaExhausted
	case reason == "TEMPORARILY_SUSPENDED",
		status == http.StatusForbidden && strings.Contains(lowerRaw, "suspended") &&
			(strings.Contains(lowerRaw, "locked your account") || strings.Contains(lowerRaw, "locked it")):
		return KindTOSViolation
	case strings.Contains(raw, "The bearer token included in the request is invalid"), status == http.StatusUnauthorized:
		return KindUnauthorized
	case reason == "FEATURE_NOT_SUPPORTED", strings.Contains(raw, "This version of Kiro is no longer supported"):
		return KindVersionUnsupported
	case contains(rateLimitReasons, reason),
		strings.Contains(lowerMsg, "suspicious activity") && strings.Contains(lowerMsg, "temporary limits"),
		strings.Contains(lowerMsg, "5-minute credit limit exceeded"),
		strings.TrimSuffix(strings.TrimSpace(lowerMsg), ".") == "too many requests, please wait before trying again":
		return KindRateLimit
	case status == http.StatusTooManyRequests || typ == "ThrottlingException":
		return KindModelCapacity
	case status == http.StatusForbidden:
		return KindForbidden
	case status >= 500, status == http.StatusRequestTimeout:
		return KindServerError
	default:
		return KindClientError
	}
}

// streamErrorStatus 给流里的 exception 帧定一个 HTTP 状态，用于分类和回给客户端（依据：AWS 错误类型的常见语义）。
func streamErrorStatus(typ string) int {
	switch typ {
	case "ThrottlingException", "ServiceQuotaExceededException":
		return http.StatusTooManyRequests
	case "ValidationException":
		return http.StatusBadRequest
	case "AccessDeniedException":
		return http.StatusForbidden
	case "ResourceNotFoundException":
		return http.StatusNotFound
	case "ServiceUnavailableException":
		return http.StatusServiceUnavailable
	case "InternalServerException":
		return http.StatusInternalServerError
	default:
		return http.StatusBadGateway
	}
}

// awsErrorType 去掉 AWS 错误类型的命名空间和后缀："com.amazon.x#ThrottlingException"、"ThrottlingException:http://…"。
func awsErrorType(t string) string {
	if i := strings.LastIndexByte(t, '#'); i >= 0 {
		t = t[i+1:]
	}
	if i := strings.IndexByte(t, ':'); i >= 0 {
		t = t[:i]
	}
	return strings.TrimSpace(t)
}

// retryAfter 解析 Retry-After 头：非负整数秒，或 HTTP 日期。
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now), true
	}
	return 0, false
}

func contains(list []string, s string) bool {
	if s == "" {
		return false
	}
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func truncateBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	b = b[:n]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
