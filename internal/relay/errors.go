package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Error 是生成失败时交给入站协议层的类型化错误。
//
// Status、Code、UpstreamCode、Message 可以直接返回给客户端，不含上游地址、账号、额度等内部细节；
// RetryAfter > 0 时应带 Retry-After 头；Err 是内部原因，只进日志。
type Error struct {
	Status int
	Code   string // 错误状态名（gRPC 风格），如 INVALID_ARGUMENT、RESOURCE_EXHAUSTED、UNAVAILABLE
	// UpstreamCode 是请求本身有问题时上游给的错误代码（如 context_length_exceeded），客户端靠它处理（提示拦截原因、
	// 上下文超长），入站有错误代码字段时带上；没有时为空。
	UpstreamCode string
	Message      string
	RetryAfter   time.Duration
	Err          error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("relay: %d %s: %v", e.Status, e.Code, e.Err)
	}
	return fmt.Sprintf("relay: %d %s: %s", e.Status, e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

func errModelNotFound(model string) *Error {
	return &Error{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "model not found: " + model, Err: ErrModelNotFound}
}

// errNoImageAccount：号池（API Key 限定的分组）里没有能生图的账号（如都是不能生图的套餐）。
func errNoImageAccount() *Error {
	return &Error{Status: http.StatusForbidden, Code: "PERMISSION_DENIED", Message: "no account in the pool can generate images",
		Err: ErrModelNotFound}
}

func errUnavailable(err error) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: "UNAVAILABLE", Message: "upstream is temporarily unavailable, retry later", Err: err}
}

func errRateLimited(retryAfter time.Duration, err error) *Error {
	return &Error{
		Status:     http.StatusTooManyRequests,
		Code:       "RESOURCE_EXHAUSTED",
		Message:    "this model is rate limited or busy, retry later",
		RetryAfter: retryAfter,
		Err:        err,
	}
}

// errFromUpstream 把不再换号的上游错误改写成给客户端的错误。
// 403 改写成 503：客户端收到 403 常以为要重新登录，而这类问题对它来说只是暂时不可用。
// 请求本身的问题（4xx）保留状态码、上游的错误说明和错误代码，去掉其余细节；429（适配建议不换号的限流）带上上游给的
// 恢复时间。
func errFromUpstream(e upstream.Failure) *Error {
	cause := upstreamCause(e)
	if e.Status == http.StatusForbidden || e.Status >= 500 {
		return errUnavailable(cause)
	}
	code, msg := clientErrorCode(e.Status), e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	err := &Error{Status: e.Status, Code: code, Message: msg, Err: cause}
	// 适配没有错误代码时可能拿错误类型填 Reason，那不是错误代码；只带短的机器码，别的不转发。
	if e.Kind == upstream.KindClientError && e.Reason != e.Type && errorCodePattern.MatchString(e.Reason) {
		err.UpstreamCode = e.Reason
	}
	if e.Status == http.StatusTooManyRequests {
		err.Code = "RESOURCE_EXHAUSTED"
		if d := time.Until(e.ResetAt); !e.ResetAt.IsZero() && d > 0 {
			err.RetryAfter = retryAfter(d)
		}
	}
	return err
}

// errorCodePattern 是能带给客户端的上游错误代码的样子（如 context_length_exceeded）。
var errorCodePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// upstreamCause 是上游错误的内部描述，只进日志。
func upstreamCause(e upstream.Failure) error {
	return fmt.Errorf("upstream HTTP %d %s %s: %s", e.Status, e.Kind, e.Reason, e.Message)
}

// StreamFailure 把读流式响应体时遇到的错误换成发给客户端的错误事件：状态码已经发出去了，只能在流里补一个错误事件，
// 客户端据此知道回复不完整，而不是把截断的内容当成正常结束。正常结束和客户端断开（请求取消）返回 nil，
// 其它读取错误是上游连接中途断开，返回 502。
func StreamFailure(err error) *Error {
	var se *upstream.StreamError
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, context.Canceled):
		return nil
	case errors.Is(err, ErrStreamIdle):
		return &Error{Status: http.StatusGatewayTimeout, Code: "DEADLINE_EXCEEDED", Message: "upstream stream idle timeout", Err: err}
	case errors.As(err, &se):
		return errMidStream(se.Failure)
	}
	return &Error{Status: http.StatusBadGateway, Code: "UNAVAILABLE", Message: "upstream connection lost mid-stream", Err: err}
}

// errMidStream 是上游在流式中途推来错误事件时给客户端的错误：和非 2xx 一样不转发上游原文；限流类给 429
// （流已经开始，带不了 Retry-After 头），其余同 errFromUpstream。
func errMidStream(e upstream.Failure) *Error {
	if (&failure{kind: e.Kind}).rateLimited() {
		return &Error{Status: http.StatusTooManyRequests, Code: "RESOURCE_EXHAUSTED",
			Message: "upstream rate limit hit mid-stream, retry later", Err: upstreamCause(e)}
	}
	return errFromUpstream(e)
}

func clientErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusRequestEntityTooLarge:
		return "INVALID_ARGUMENT"
	default:
		return "FAILED_PRECONDITION"
	}
}

// failure 记录一次换号重试前的失败，重试用完或没号可选时据此决定返回什么。
type failure struct {
	kind     upstream.Kind // 传输失败时为空
	err      error
	cooldown time.Duration // 这次失败让账号冷却了多久，0 表示没冷却
}

// unreachable 报告失败是否是没拿到上游响应（连不上上游或代理、流式第一个事件之前断开或超时）。
func (f *failure) unreachable() bool {
	return f != nil && f.kind == ""
}

// rateLimited 报告失败是否属于限流类（额度、限流、容量）。
func (f *failure) rateLimited() bool {
	if f == nil {
		return false
	}
	switch f.kind {
	case upstream.KindQuotaExhausted, upstream.KindRateLimit, upstream.KindModelCapacity:
		return true
	}
	return false
}

// exhaustedError 在没有账号可再试时（号池不可用，或尝试次数用完）给出返回给客户端的错误。
// poolErr 是最后一次选号的错误，可为 nil（尝试次数用完）；last 是最近一次上游失败，可为 nil。
// minCooldown 是本次请求里施加过的最短冷却，用作 Retry-After 的兜底。
// 最后一次是连不上时回 503：用量记的也是连不上，这时号池给的恢复时间可能只是代理故障的暂停到期，不是限流。
func exhaustedError(poolErr error, last *failure, minCooldown time.Duration) *Error {
	var ue *pool.UnavailableError
	switch {
	case last.unreachable():
		return errUnavailable(last.err)
	case errors.As(poolErr, &ue) && !ue.RetryAt.IsZero():
		return errRateLimited(retryAfter(time.Until(ue.RetryAt)), poolErr)
	case errors.As(poolErr, &ue) && ue.Busy:
		return errRateLimited(time.Second, poolErr)
	case last.rateLimited():
		return errRateLimited(retryAfter(minCooldown), last.err)
	case last != nil:
		return errUnavailable(last.err)
	case poolErr != nil:
		return errUnavailable(poolErr)
	default:
		return errUnavailable(errors.New("exhausted account retries"))
	}
}

// retryAfter 把时长向上取到秒，至少 1 秒。
func retryAfter(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if r := d % time.Second; r != 0 {
		d += time.Second - r
	}
	return d
}
