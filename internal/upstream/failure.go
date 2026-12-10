package upstream

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Kind 是上游失败的通用分类，执行层按它决定冷却、换号或停用。名字和同系列项目的同名分类含义一致。
// 上游特有的失败由适配用自己的 Kind 加上 Advice 给出处理建议。
type Kind string

const (
	KindUnauthorized   Kind = "unauthorized"    // 凭据无效或失效：停用账号，换号
	KindTOSViolation   Kind = "tos_violation"   // 账号被上游停用（封禁），要人工处理：停用账号，不换号
	KindForbidden      Kind = "forbidden"       // 其它 403：不换号（可能是请求内容触发的，换号会连累别的账号）
	KindQuotaExhausted Kind = "quota_exhausted" // 额度用完：冷却到额度窗口重置，换号
	KindRateLimit      Kind = "rate_limit"      // 账号级限流：按恢复时间或连续次数冷却，换号
	KindModelCapacity  Kind = "model_capacity"  // 模型容量不足，和账号无关：短暂冷却，换号
	KindServerError    Kind = "server_error"    // 5xx、408：冷却，换号
	KindClientError    Kind = "client_error"    // 请求本身的问题：不换号，原样告诉客户端
)

// Kinds 是全部通用分类。
var Kinds = []Kind{KindUnauthorized, KindTOSViolation, KindForbidden, KindQuotaExhausted, KindRateLimit,
	KindModelCapacity, KindServerError, KindClientError}

// Failure 是对一次上游失败的分类：非 2xx 响应，或事件流里的错误事件。
type Failure struct {
	Status int
	Kind   Kind
	// Reason 是上游给的错误代码，没有时为空；Type 是上游的错误类型，没有时为空。
	Reason string
	Type   string
	// Message 是错误说明，截到 MessageLimit 个字符。
	Message string
	// ResetAt 是上游给的恢复时间，没给或已过时为零值。
	ResetAt time.Time
	// Raw 是上游错误的原文，截到 RawLimit 字节，记进失败请求的详情供排查，不发给客户端。
	Raw string
	// Advice 是适配的处理建议（上游特有的失败，或适配要改通用分类的默认处理时），非 nil 时执行层照它做，
	// 不看 Kind 的默认处理。
	Advice *Advice
}

// Advice 是适配对一次失败的处理建议，执行层只认这几种通用动作。
type Advice struct {
	// Backoff 非 nil 时先在同一账号上退避重试，重试用完（或上游要等的时间超过上限）后再按下面的处理。
	Backoff *Backoff
	// Retry 为真时换号重试，否则把错误返回给客户端。
	Retry bool
	// Cooldown > 0 时让账号的这个模型冷却这么久。
	Cooldown time.Duration
	// Disable 非空时停用账号，值是停用原因（管理端显示）。
	Disable string
}

// Backoff 是同号退避重试：上游暂时忙（过载、偶发的服务端错误）时等一下在同一账号上再试，不换号（换号会丢掉这个账号
// 上的缓存）。同一次请求里每个账号最多重试 Max 次。
type Backoff struct {
	Max int
	// Base 是第一次重试前的等待，之后每次翻倍，单次不超过 Cap；JitterMax > JitterMin 时每次另加 [JitterMin, JitterMax)
	// 的随机等待。
	Base, Cap            time.Duration
	JitterMin, JitterMax time.Duration
	// MaxWait 是接受上游建议等待（Failure.ResetAt）的上限：给了且不超过它就按它等（不加随机），超过就不同号重试。
	MaxWait time.Duration
}

func (f *Failure) Error() string {
	return fmt.Sprintf("upstream HTTP %d %s %s %s: %s", f.Status, f.Kind, f.Type, f.Reason, f.Message)
}

// StreamError 是上游在事件流里推来的错误：HTTP 状态已经是 200。读 Stream 时作为 error 返回，之后的读取都返回它。
type StreamError struct {
	Failure
}

func (e *StreamError) Error() string { return "upstream error event in stream: " + e.Failure.Error() }

const (
	// MessageLimit 是 Failure.Message 的最大字符数，RawLimit 是 Failure.Raw 的最大字节数。
	MessageLimit = 500
	RawLimit     = 8 << 10
)

// NewFailure 用状态码、分类、说明和原文构造 Failure，说明和原文按上限截断。
func NewFailure(status int, kind Kind, message string, raw []byte) Failure {
	return Failure{Status: status, Kind: kind, Message: TruncateRunes(strings.TrimSpace(message), MessageLimit),
		Raw: TruncateBytes(raw, RawLimit)}
}

// RetryAfter 解析 Retry-After 头：非负整数秒，或 HTTP 日期。
func RetryAfter(h http.Header, now time.Time) (time.Duration, bool) {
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

// TruncateRunes 把 s 截到 n 个字符，截过的末尾加省略号。
func TruncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// TruncateBytes 把 b 截到最多 n 字节，不截断 UTF-8 字符。
func TruncateBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	b = b[:n]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
