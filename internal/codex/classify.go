package codex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/upstream"
)

// Codex 特有的失败分类，带处理建议（Advice）。
const (
	// KindModelUnsupported：账号用不了这个模型（model_not_found），冷却这个账号的这个模型、换号。
	KindModelUnsupported upstream.Kind = "model_unsupported"
	// KindVerification：账号要先完成身份验证，人工处理前不能用，停用、换号。
	KindVerification upstream.Kind = "identity_verification"
	// KindChallenge：被 Cloudflare 拦了（人机验证页、路径被挡），多半和出口有关，冷却一会儿、换号。
	KindChallenge upstream.Kind = "cloudflare_challenge"
)

var _ upstream.KindLister = (*Adapter)(nil)

// Kinds 列出 Codex 特有的失败分类（用量里归到上游返回的失败）。
func (a *Adapter) Kinds() []upstream.Kind {
	return []upstream.Kind{KindModelUnsupported, KindVerification, KindChallenge}
}

const (
	modelUnsupportedCooldown = 30 * time.Minute
	challengeCooldown        = 5 * time.Minute
	// turnRateLimitCooldown 是轮次限流（turn_rate_limit_exceeded）没给恢复时间时这个账号这个模型的冷却。
	turnRateLimitCooldown = time.Minute
	// maxRetryAfter 是同号重试接受上游建议等待（Retry-After）的上限，超过就不在这个账号上等。
	maxRetryAfter = 4 * time.Minute
)

// 上游暂时忙时的同号退避重试：
//   - 过载（server_is_overloaded、slow_down、模型容量不足）最多 3 次，0.5、1、2 秒（单次最多 8 秒），用完换号，不冷却
//     账号（容量和账号无关）；
//   - 服务端出错（503 且错误代码是 server_error）最多 5 次，0.5、1、2、2、2 秒，每次另加 50～250 毫秒随机，用完把错误
//     返回给客户端，不换号。
var (
	overloadBackoff    = upstream.Backoff{Max: 3, Base: 500 * time.Millisecond, Cap: 8 * time.Second, MaxWait: maxRetryAfter}
	serverErrorBackoff = upstream.Backoff{Max: 5, Base: 500 * time.Millisecond, Cap: 2 * time.Second,
		JitterMin: 50 * time.Millisecond, JitterMax: 250 * time.Millisecond, MaxWait: maxRetryAfter}
)

// apiError 是 Codex 的错误体：{"error":{"type","code","message","resets_at","resets_in_seconds"}}，也有
// {"detail":"…"} 和顶层 code、message 的写法。
type apiError struct {
	Type            string `json:"type"`
	Code            string `json:"code"`
	Message         string `json:"message"`
	ResetsAt        int64  `json:"resets_at"`
	ResetsInSeconds int64  `json:"resets_in_seconds"`
}

func parseAPIError(body []byte) apiError {
	var v struct {
		apiError
		Error  json.RawMessage `json:"error"`
		Detail any             `json:"detail"`
	}
	_ = json.Unmarshal(body, &v)
	e := v.apiError
	var nested apiError
	if json.Unmarshal(v.Error, &nested) == nil {
		e = mergeError(e, nested)
	} else {
		var code string
		if json.Unmarshal(v.Error, &code) == nil && e.Code == "" {
			e.Code = code
		}
	}
	if e.Message == "" {
		if s, ok := v.Detail.(string); ok {
			e.Message = s
		}
	}
	return e
}

// mergeError 用 b 的非空字段补 a。
func mergeError(a, b apiError) apiError {
	if b.Type != "" {
		a.Type = b.Type
	}
	if b.Code != "" {
		a.Code = b.Code
	}
	if b.Message != "" {
		a.Message = b.Message
	}
	if b.ResetsAt != 0 {
		a.ResetsAt = b.ResetsAt
	}
	if b.ResetsInSeconds != 0 {
		a.ResetsInSeconds = b.ResetsInSeconds
	}
	return a
}

// Classify 给非 2xx 的响应分类。错误代码未实抓核对。
func (a *Adapter) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Failure {
	e := parseAPIError(body)
	msg := e.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(status)
		}
	}
	if requestRejected(e.Code) {
		status = http.StatusBadRequest
	}
	f := upstream.NewFailure(status, classify(status, e, string(body), false), msg, body)
	f.Reason, f.Type = e.Code, e.Type
	if f.Reason == "" {
		f.Reason = e.Type
	}
	if h == nil {
		h = errorHeaders(body)
	}
	f.ResetAt = resetAt(e, h, now)
	f.Advice = advice(f, e.Code, noMoreRetry(h) || noMoreRetry(errorHeaders(body)), now)
	return f
}

// classifyEvent 给流里的错误事件分类：response.failed 的错误在 response.error，error 事件的在 error 或顶层
// （顶层的 type 是事件名，不是错误类型）。WebSocket 上的错误事件可能在顶层带上游的状态码（status）和响应头
// （headers），带了状态码时照非 2xx 的响应分类。未实抓核对。
func (a *Adapter) classifyEvent(data []byte) upstream.Failure {
	var v struct {
		Code       string    `json:"code"`
		Message    string    `json:"message"`
		Status     int       `json:"status"`
		StatusCode int       `json:"status_code"`
		Error      *apiError `json:"error"`
		Response   struct {
			Error *apiError `json:"error"`
		} `json:"response"`
	}
	_ = json.Unmarshal(data, &v)
	e := apiError{Code: v.Code, Message: v.Message}
	if v.Error != nil {
		e = mergeError(e, *v.Error)
	}
	if v.Response.Error != nil {
		e = mergeError(e, *v.Response.Error)
	}
	status, kind, msg := max(v.Status, v.StatusCode), upstream.Kind(""), e.Message
	if requestRejected(e.Code) {
		status = http.StatusBadRequest
	}
	if status >= 400 && status <= 599 {
		kind = classify(status, e, string(data), false)
		if msg == "" {
			msg = http.StatusText(status)
		}
	} else {
		kind = classify(0, e, "", true)
		status = map[upstream.Kind]int{
			upstream.KindQuotaExhausted: http.StatusTooManyRequests, upstream.KindRateLimit: http.StatusTooManyRequests,
			upstream.KindModelCapacity: http.StatusServiceUnavailable, upstream.KindClientError: http.StatusBadRequest,
			upstream.KindUnauthorized: http.StatusUnauthorized, upstream.KindTOSViolation: http.StatusForbidden,
			upstream.KindForbidden: http.StatusForbidden, KindModelUnsupported: http.StatusNotFound,
			KindVerification: http.StatusForbidden,
		}[kind]
		if status == 0 {
			status = http.StatusBadGateway
		}
	}
	f := upstream.NewFailure(status, kind, msg, data)
	f.Reason, f.Type = e.Code, e.Type
	if f.Reason == "" {
		f.Reason = e.Type
	}
	h := errorHeaders(data)
	now := time.Now()
	f.ResetAt = resetAt(e, h, now)
	f.Advice = advice(f, e.Code, noMoreRetry(h), now)
	return f
}

// errorHeaders 取错误对象里带的响应头（error.headers，流里的错误事件也可能在 response.error.headers，WebSocket 上的
// 错误事件在顶层 headers），没有时为 nil。未实抓核对。
func errorHeaders(body []byte) http.Header {
	for _, p := range []string{"error.headers", "response.error.headers", "headers"} {
		if v := gjson.GetBytes(body, p); v.IsObject() {
			h := http.Header{}
			v.ForEach(func(k, val gjson.Result) bool {
				h.Set(k.String(), val.String())
				return true
			})
			return h
		}
	}
	return nil
}

// noMoreRetry 报告上游是否不让在这个账号上再试（x-retry-metadata: NO_MORE_RETRY），这时跳过同号重试。未实抓核对。
func noMoreRetry(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("X-Retry-Metadata")), "NO_MORE_RETRY")
}

// classify 是分类规则。stream 为真时是流里的错误事件（没有 HTTP 状态码，status 为 0）。
func classify(status int, e apiError, body string, stream bool) upstream.Kind {
	code := strings.ToLower(strings.TrimSpace(e.Code))
	typ := strings.ToLower(strings.TrimSpace(e.Type))
	msg := strings.ToLower(e.Message)
	body = strings.ToLower(body)
	switch {
	case requestRejected(code):
		return upstream.KindClientError
	case isCapacity(code, typ, msg):
		// 容量不足可能是 400、429、503，只认结构化字段。
		return upstream.KindModelCapacity
	case !stream && status == http.StatusTooManyRequests:
		// 429 只有 type=usage_limit_reached 才是额度用完，其余是临时限流。
		if typ == "usage_limit_reached" {
			return upstream.KindQuotaExhausted
		}
		return upstream.KindRateLimit
	case code == "unsupported_value", stream && code == "invalid_prompt":
		return upstream.KindClientError
	case code == "model_not_found" && (stream || status == 400 || status == 403 || status == 404):
		return KindModelUnsupported
	}
	signals := []string{code, typ, msg, body}
	switch {
	case anyOf(signals, isVerification):
		return KindVerification
	case anyOf(signals, isBanned):
		return upstream.KindTOSViolation
	case anyOf([]string{code, typ}, isExpiredCredential), status == http.StatusUnauthorized,
		(status == http.StatusForbidden) && anyOf([]string{msg, body}, isExpiredCredential):
		return upstream.KindUnauthorized
	case status == http.StatusForbidden && isChallenge(body):
		return KindChallenge
	case !stream && status == http.StatusNotFound && strings.TrimSpace(body) == "":
		return KindChallenge
	case anyOf([]string{code, typ}, isQuotaSignal), status == http.StatusPaymentRequired:
		return upstream.KindQuotaExhausted
	case anyOf([]string{code, typ}, isUsageLimit):
		return upstream.KindQuotaExhausted
	case anyOf([]string{code, typ}, isRateLimit):
		return upstream.KindRateLimit
	case strings.Contains(msg, "usage limit") || strings.Contains(body, "usage limit"):
		return upstream.KindQuotaExhausted
	case isQuotaMessage(msg) || isQuotaMessage(body):
		return upstream.KindQuotaExhausted
	case strings.Contains(msg, "rate limit") || strings.Contains(body, "rate limit"):
		return upstream.KindRateLimit
	case status == http.StatusTooManyRequests:
		return upstream.KindRateLimit
	case stream && typ == "invalid_request_error":
		return upstream.KindClientError
	}
	switch {
	case status == 400 || status == 404 || status == 409 || status == 422:
		return upstream.KindClientError
	case status == http.StatusForbidden:
		return upstream.KindForbidden
	}
	return upstream.KindServerError // 408、5xx、流里没认出的错误
}

func anyOf(values []string, pred func(string) bool) bool {
	for _, v := range values {
		if v != "" && pred(v) {
			return true
		}
	}
	return false
}

func isCapacity(code, typ, msg string) bool {
	switch typ {
	case "", "server_error", "service_unavailable_error", "invalid_request_error", "rate_limit_error",
		"server_is_overloaded", "slow_down":
	default:
		return false
	}
	if code == "server_is_overloaded" || code == "slow_down" {
		return true
	}
	if code != "" && code != "server_error" && code != "service_unavailable_error" {
		return false
	}
	return typ == "server_is_overloaded" || typ == "slow_down" || msg == "server_is_overloaded" || msg == "slow_down" ||
		strings.Contains(msg, "selected model is at capacity") || strings.Contains(msg, "server is overloaded") ||
		strings.Contains(msg, "server_overloaded")
}

// requestRejected 报告错误代码是不是上游对这次请求内容的最终拒绝：内容策略拦截（网络安全、生物风险、错位行为、
// 内容政策）和上下文超长。换号、重试都一样被拒（换号还会把被拦的内容发给更多账号），所以算请求本身的问题、状态码
// 按 400，错误代码原样告诉客户端：官方 CLI 按它提示拦截原因、上下文超长。代码取自官方 CLI 0.177.1 认的错误代码；
// 上游在 HTTP、事件流、WebSocket 上的错误形态未实抓核对，不管带不带状态码、错误类型都认。
func requestRejected(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "cyber_policy", "bio_policy", "misalignment_policy_violation", "content_policy_violation", "context_length_exceeded":
		return true
	}
	return false
}

func isVerification(v string) bool {
	return v == "identity_verification_required" || v == "verification_required" ||
		strings.Contains(v, "identity verification is required")
}

func isBanned(v string) bool {
	switch v {
	case "account_banned", "account_deactivated", "account_disabled", "account_suspended", "deactivated_workspace",
		"organization_disabled", "workspace_deactivated":
		return true
	}
	for _, s := range []string{"account is banned", "account has been banned", "account deactivated",
		"account has been deactivated", "account disabled", "account has been disabled", "account suspended",
		"organization has been disabled", "workspace has been deactivated", "deactivated_workspace"} {
		if strings.Contains(v, s) {
			return true
		}
	}
	return false
}

func isExpiredCredential(v string) bool {
	switch v {
	case "token_invalid", "token_invalidated", "token_expired", "token_revoked", "refresh_token_invalidated",
		"unauthorized", "invalid_api_key", "authentication_error", "access_token_expired":
		return true
	}
	for _, s := range []string{"token revoked", "token invalidated", "token invalid", "token expired", "unauthorized",
		"invalid api key"} {
		if strings.Contains(v, s) {
			return true
		}
	}
	return false
}

func isUsageLimit(v string) bool {
	return v == "usage_limit_reached" || v == "workspace_owner_usage_limit_reached" ||
		v == "workspace_member_usage_limit_reached"
}

func isRateLimit(v string) bool {
	return v == "rate_limit_exceeded" || v == "rate_limit_reached" || v == "rate_limit_error" || v == "turn_rate_limit_exceeded"
}

func isQuotaSignal(v string) bool {
	switch v {
	case "quota_exhausted", "quota_exceeded", "payment_required", "insufficient_quota",
		"workspace_owner_credits_depleted", "workspace_member_credits_depleted":
		return true
	}
	return strings.HasPrefix(v, "billing_limit")
}

func isQuotaMessage(v string) bool {
	return strings.Contains(v, "quota") || strings.Contains(v, "payment required") || strings.Contains(v, "billing limit")
}

func isChallenge(body string) bool {
	for _, s := range []string{"cf-mitigated", "cf-chl-bypass", "_cf_chl", "cf_chl", "attention required", "just a moment"} {
		if strings.Contains(body, s) {
			return true
		}
	}
	return false
}

// resetAt 取恢复时间：错误体的 resets_at、resets_in_seconds，其次 Retry-After 头。已过的不算。
func resetAt(e apiError, h http.Header, now time.Time) time.Time {
	var t time.Time
	switch {
	case e.ResetsAt > 0:
		t = time.Unix(e.ResetsAt, 0)
	case e.ResetsInSeconds > 0:
		t = now.Add(time.Duration(e.ResetsInSeconds) * time.Second)
	case h != nil:
		if d, ok := upstream.RetryAfter(h, now); ok {
			t = now.Add(d)
		}
	}
	if !t.After(now) {
		return time.Time{}
	}
	return t
}

// advice 给处理建议：Codex 特有的分类，以及过载、服务端出错（同号退避重试，见 overloadBackoff）和轮次限流（冷却这个
// 账号的这个模型，错误返回给客户端、不换号）；其余返回 nil，执行层按通用规则处理。code 是上游的错误代码，noMore 为真时
// 上游不让在这个账号上再试，不同号重试。
func advice(f upstream.Failure, code string, noMore bool, now time.Time) *upstream.Advice {
	backoff := func(b *upstream.Backoff) *upstream.Backoff {
		if noMore {
			return nil
		}
		return b
	}
	switch {
	case f.Kind == KindModelUnsupported:
		return &upstream.Advice{Retry: true, Cooldown: modelUnsupportedCooldown}
	case f.Kind == KindVerification:
		return &upstream.Advice{Retry: true, Disable: "账号要先完成身份验证"}
	case f.Kind == KindChallenge:
		return &upstream.Advice{Retry: true, Cooldown: challengeCooldown}
	case f.Kind == upstream.KindModelCapacity:
		return &upstream.Advice{Backoff: backoff(&overloadBackoff), Retry: true}
	case f.Kind == upstream.KindServerError && f.Status == http.StatusServiceUnavailable && strings.EqualFold(code, "server_error"):
		return &upstream.Advice{Backoff: backoff(&serverErrorBackoff)}
	case strings.EqualFold(code, "turn_rate_limit_exceeded"):
		cooldown := turnRateLimitCooldown
		if !f.ResetAt.IsZero() {
			cooldown = f.ResetAt.Sub(now)
		}
		return &upstream.Advice{Cooldown: cooldown}
	}
	return nil
}

// classifyRefresh 给刷新令牌的失败分类：refresh token 过期、
// 被重复使用、被作废是凭据失效；账号被停用是封禁；其余（含 401，可能是临时的授权故障）按上游出错处理，稍后再试。
func classifyRefresh(status int, body []byte) upstream.Failure {
	e := parseAPIError(body)
	code := strings.ToLower(e.Code)
	msg := e.Message
	switch {
	case code == "refresh_token_expired":
		msg = "refresh token 已过期，要重新登录"
	case code == "refresh_token_reused":
		msg = "refresh token 已经用过（可能在别处刷新了），要重新登录"
	case code == "refresh_token_invalidated":
		msg = "refresh token 已作废，要重新登录"
	}
	kind := upstream.KindServerError
	switch {
	case code == "refresh_token_expired" || code == "refresh_token_reused" || code == "refresh_token_invalidated":
		kind = upstream.KindUnauthorized
	case strings.Contains(strings.ToLower(e.Message), "account has been deactivated"):
		kind = upstream.KindTOSViolation
	case msg == "":
		msg = fmt.Sprintf("刷新令牌失败（HTTP %d）", status)
	}
	f := upstream.NewFailure(status, kind, msg, body)
	f.Reason, f.Type = e.Code, e.Type
	return f
}
