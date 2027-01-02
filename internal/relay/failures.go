package relay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 没拿到上游响应就失败的请求也记一条用量，用量页能看到客户端为什么失败。拿到了上游响应的失败由 recordFailure 记。

// 这类失败在用量详情里的原因分类（上游失败的分类见 upstream.Kind）。
const (
	KindNoAccount       = "no_account"        // 没有可用账号（都在冷却、并发满了等不到名额）
	KindModelNotFound   = "model_not_found"   // 没有账号的目录能解析出请求的模型
	KindCanceled        = "canceled"          // 客户端在拿到结果前取消
	KindTransport       = "transport"         // 尝试过的账号都连不上上游（或取不到令牌）
	KindProxy           = "proxy"             // 最后尝试的账号连不上它绑定的代理（请求没到上游）
	KindKeyQuota        = "key_quota"         // API Key 的 Token 额度用完
	KindKeyConcurrency  = "key_concurrency"   // API Key 的并发满了，没排上或等超时（见 keylimit.go）
	KindKeyRate         = "key_rate"          // API Key 的每分钟请求数满了
	KindModelNotAllowed = "model_not_allowed" // API Key 不允许请求这个模型
	KindInvalidRequest  = "invalid_request"   // 请求本身有问题，转换成上游请求时就发现了（没有发往上游）
	KindRequestTooLarge = "request_too_large" // 请求体超过入站上限（没读完，没有发往上游）
	KindInputTooLarge   = "input_too_large"   // 一条用户消息的文字超过官方客户端的上限（没有发往上游，见 inputlimit.go）
)

// 失败来源：用量页给失败记录标出错误是谁给的，并按它筛选（上游错误、本地错误）。
const (
	SourceUpstream = "upstream" // 上游返回了错误
	SourceGateway  = "gateway"  // 网关自己拦下或中止，没有发往上游（或不再等上游）
	SourceNetwork  = "network"  // 连不上上游或代理
	SourceClient   = "client"   // 客户端在拿到结果前断开
)

// failureSources 是通用失败分类（用量详情的 error.kind）的来源，适配特有的分类（upstream.KindLister）都算上游。
// 没有可用账号、流式空闲超时算网关：起因常在上游，但不再发、断开是网关按设置做的决定。
var failureSources = map[string]string{
	string(upstream.KindUnauthorized):   SourceUpstream,
	string(upstream.KindTOSViolation):   SourceUpstream,
	string(upstream.KindForbidden):      SourceUpstream,
	string(upstream.KindQuotaExhausted): SourceUpstream,
	string(upstream.KindRateLimit):      SourceUpstream,
	string(upstream.KindModelCapacity):  SourceUpstream,
	string(upstream.KindServerError):    SourceUpstream,
	string(upstream.KindClientError):    SourceUpstream,
	KindKeyQuota:                        SourceGateway,
	KindKeyConcurrency:                  SourceGateway,
	KindKeyRate:                         SourceGateway,
	KindModelNotAllowed:                 SourceGateway,
	KindInvalidRequest:                  SourceGateway,
	KindRequestTooLarge:                 SourceGateway,
	KindInputTooLarge:                   SourceGateway,
	KindPoolPaused:                      SourceGateway,
	KindModelNotFound:                   SourceGateway,
	KindNoAccount:                       SourceGateway,
	KindStreamIdle:                      SourceGateway,
	KindTransport:                       SourceNetwork,
	KindProxy:                           SourceNetwork,
	KindCanceled:                        SourceClient,
}

// adapterKinds 返回适配特有的失败分类（适配没实现 upstream.KindLister 时为空）。
func adapterKinds(up upstream.Upstream) map[string]bool {
	out := map[string]bool{}
	if l, ok := up.(upstream.KindLister); ok {
		for _, k := range l.Kinds() {
			if _, generic := failureSources[string(k)]; !generic && k != "" {
				out[string(k)] = true
			}
		}
	}
	return out
}

// FailureSource 返回失败分类的来源（Source*），不认识的分类（老记录没有分类）返回空。零值的 Relay 只认通用分类。
func (r *Relay) FailureSource(kind string) string {
	if src, ok := failureSources[kind]; ok {
		return src
	}
	if r.upKinds[kind] {
		return SourceUpstream
	}
	return ""
}

// callerKinds 是调用方自己造成的失败：请求本身有错（上游回 4xx 或转换时就发现）、客户端断开、被 Key 的额度、请求限制或
// 允许的模型拦下、模型不存在。概览的请求健康不把它们算进可用率。
var callerKinds = map[string]bool{
	string(upstream.KindClientError): true,
	KindInvalidRequest:               true,
	KindRequestTooLarge:              true,
	KindInputTooLarge:                true,
	KindCanceled:                     true,
	KindKeyQuota:                     true,
	KindKeyConcurrency:               true,
	KindKeyRate:                      true,
	KindModelNotAllowed:              true,
	KindModelNotFound:                true,
}

// CallerFailure 报告失败分类是不是调用方自己造成的（见 callerKinds）。
func CallerFailure(kind string) bool {
	return callerKinds[kind]
}

// FailureKinds 返回来源是 sources 之一的失败分类（含适配特有的），按字母排序。
func (r *Relay) FailureKinds(sources ...string) []string {
	var out []string
	for kind, src := range failureSources {
		if slices.Contains(sources, src) {
			out = append(out, kind)
		}
	}
	if slices.Contains(sources, SourceUpstream) {
		for kind := range r.upKinds {
			out = append(out, kind)
		}
	}
	slices.Sort(out)
	return out
}

// 请求没发到上游就失败（代理拒绝连接、握手被重置、连接超时，或经代理、直连到上游的 TLS 握手超时）多半是偶发的，上游
// 也没收到请求、不会计量：先不暂停账号，每次等 unsentRetryDelay 在同一账号上重试，最多 Policy.ConnectRetries 次；
// 还失败时，代理故障暂停这个账号 proxyPause，其余换号。暂停让代理恢复后很快能重新用上，也不至于每个请求都先撞一次。
const (
	unsentRetryDelay = time.Second
	proxyPause       = time.Minute
)

// StatusClientClosed 是客户端取消请求时记的状态码（nginx 的约定），客户端实际上收不到它。
const StatusClientClosed = 499

// clientUA 把调用方的 User-Agent 截到能记进用量的长度。
func clientUA(ua string) string {
	if len(ua) > userAgentLimit {
		return ua[:userAgentLimit]
	}
	return ua
}

// noResponseKind 判断没拿到上游响应的失败属于哪一类。最后一次尝试是连不上（含流式第一帧之前断开、空闲超时）时
// 按那次尝试的分类记。
func noResponseKind(err *Error, tr *trace) string {
	switch {
	case errors.Is(err.Err, ErrModelNotFound):
		return KindModelNotFound
	case errors.Is(err.Err, context.Canceled), errors.Is(err.Err, context.DeadlineExceeded):
		return KindCanceled
	}
	if n := len(tr.attempts); n > 0 && connectFailure(tr.attempts[n-1].Result) {
		return tr.attempts[n-1].Result
	}
	return KindNoAccount
}

// connectFailure 报告尝试结果是不是没拿到可用的上游响应：连不上上游、连不上代理、流式第一帧之前空闲超时。
func connectFailure(result string) bool {
	return result == KindTransport || result == KindProxy || result == KindStreamIdle
}

// recordNoResponse 为没拿到可用的上游响应就失败的请求记一条用量：状态码是返回给客户端的（客户端取消记 499），
// 账号是最后尝试的那个（没尝试过为 0），详情里带尝试列表和失败原因。最后一次尝试上游已经响应、交给客户端之前断开
// （见 trace.lost）时，详情另记上游的连接方式、时间点、请求 ID 和请求的结构摘要，同上游返回错误的请求。
func (r *Relay) recordNoResponse(ctx context.Context, req Request, tr *trace, err *Error) {
	kind := noResponseKind(err, tr)
	status := err.Status
	// 失败说明记真正的原因：取消、连不上时回给客户端的是通用说明（upstream is temporarily unavailable），
	// 记进用量没有信息量，还会让人以为是上游出了问题。
	msg := err.Message
	var accountID int64
	if n := len(tr.attempts); n > 0 {
		last := tr.attempts[n-1]
		accountID = last.AccountID
		if connectFailure(kind) && last.Error != "" {
			msg = last.Error
		}
	}
	if kind == KindCanceled {
		status, msg = StatusClientClosed, "客户端在拿到结果前断开"
	}
	uerr := &store.UsageError{Kind: kind, Message: msg}
	if c := tr.lostLast(); c != nil && kind != KindCanceled {
		tr.request = requestSummary(req.Body, c.up)
		r.enqueueUsage(r.rejectedRecord(ctx, req, tr.start, accountID, status, tr.usageDetail(c, uerr, nil)))
		return
	}
	var timings *store.UsageTimings
	if wait, key := tr.cooldownWaitMs(), tr.keyWaitMs(); wait != nil || key != nil {
		timings = &store.UsageTimings{CooldownWaitMs: wait, KeyWaitMs: key}
	}
	r.enqueueUsage(r.rejectedRecord(ctx, req, tr.start, accountID, status, store.UsageDetail{
		Timings:  timings,
		Attempts: tr.attempts,
		Error:    uerr,
	}))
}

// recordKeyRejected 记一条被 Key 的请求限制拒绝（或排队时客户端断开）的请求，详情里带排队等了多久。
func (r *Relay) recordKeyRejected(ctx context.Context, req Request, start time.Time, waited time.Duration, status int, kind, message string) {
	var timings *store.UsageTimings
	if waited > 0 {
		timings = &store.UsageTimings{KeyWaitMs: ms(waited)}
	}
	r.enqueueUsage(r.rejectedRecord(ctx, req, start, 0, status, store.UsageDetail{
		Timings: timings,
		Error:   &store.UsageError{Kind: kind, Message: message},
	}))
}

// RecordRejected 记一条在网关这一层就被拒绝、没有经过上游的请求（API Key 的额度用完、不允许该模型）。
// start 是收到请求的时间，status 是返回给客户端的状态码。
func (r *Relay) RecordRejected(ctx context.Context, req Request, start time.Time, status int, kind, message string) {
	r.enqueueUsage(r.rejectedRecord(ctx, req, start, 0, status, store.UsageDetail{
		Error: &store.UsageError{Kind: kind, Message: message},
	}))
}

func (r *Relay) rejectedRecord(ctx context.Context, req Request, start time.Time, accountID int64, status int, detail store.UsageDetail) *store.UsageRecord {
	now := time.Now()
	if detail.Transport == nil {
		detail.Transport = &store.UsageTransport{}
	}
	detail.Transport.Client = req.clientTransport()
	if detail.Image == nil {
		detail.Image = imageRequest(req.Op, req.Body)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		slog.ErrorContext(ctx, "用量详情序列化失败", "err", err)
	}
	return &store.UsageRecord{
		RequestID:    logx.RequestID(ctx),
		APIKeyID:     req.APIKeyID,
		AccountID:    accountID,
		RequestModel: req.requestModel(),
		Protocol:     req.Protocol,
		StatusCode:   status,
		Stream:       req.Stream,
		LatencyMs:    now.Sub(start).Milliseconds(),
		CreatedAt:    now.UnixMilli(),
		ClientIP:     req.ClientIP,
		UserAgent:    clientUA(req.UserAgent),
		Detail:       raw,
	}
}
