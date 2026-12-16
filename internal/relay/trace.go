package relay

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// trace 记录一次生成请求的过程：每次换号尝试的结果，最终写进用量记录的详情（store.UsageDetail）。
type trace struct {
	start    time.Time
	attempts []store.UsageAttempt
	affinity *store.UsageAffinity
	// cooldownWait 是这次请求等冷却的累计时长（见 waitCooldown），keyWait 是等 Key 并发名额的时长（见 keylimit.go）。
	cooldownWait time.Duration
	keyWait      time.Duration
	// request、requestBody 是失败请求的结构摘要和正文保存结果（见 recordFailure）；成功时只有上游删了推理才记摘要（见 recordUsage）。
	request     *store.UsageRequestSummary
	requestBody string
	// stopReason、upstreamStop 是响应的结束状态和没完成的原因（见 upstream.Usage），上游没完整返回时为空。
	stopReason, upstreamStop string
	// reasoningRemoved 是上游从输入里删掉的推理条目数（按原因，见 upstream.Usage.ReasoningRemoved）。
	reasoningRemoved map[string]int64
	// client 是客户端的连接方式（store.TransportHTTP 等），账号检测为空。
	client string
	// replayed 是入站换回上游原始输出的回复条数（见 Request.Replayed）。
	replayed int
	// image 是生图、改图的参数和结果（见 imageRequest、imageResult），别的请求为空。
	image *store.UsageImage
	// lost 是上游已经响应、交给客户端之前（流式是第一个事件之前，非流式是读完之前）读取失败的那次尝试：断开、空闲超时、
	// 流不完整。它是最后一次尝试时，失败记录照它记上游的连接方式和时间点（见 recordNoResponse）。
	lost *call
}

// cooldownWaitMs 返回等冷却的累计毫秒数，没等过时为 nil。
func (t *trace) cooldownWaitMs() *int64 {
	if t.cooldownWait <= 0 {
		return nil
	}
	return ms(t.cooldownWait)
}

// keyWaitMs 返回等 Key 并发名额的毫秒数，没等过时为 nil。
func (t *trace) keyWaitMs() *int64 {
	if t.keyWait <= 0 {
		return nil
	}
	return ms(t.keyWait)
}

// add 记一次尝试。started 是这次尝试开始选号的时间，耗时含选号等待。
func (t *trace) add(try int, lease *pool.Lease, started time.Time, status int, result, errMsg string, cooldown time.Duration) {
	t.attempts = append(t.attempts, store.UsageAttempt{
		Try:        try,
		AccountID:  lease.Account.ID,
		Account:    lease.Account.Label(),
		Model:      lease.Model,
		Status:     status,
		Result:     result,
		Error:      errMsg,
		CooldownMs: cooldown.Milliseconds(),
		DurationMs: time.Since(started).Milliseconds(),
	})
}

// call 是最终那次尝试（成功，或决定了最终结果的失败）的信息。
type call struct {
	try        int
	started    time.Time
	lease      *pool.Lease
	up         *upstream.Call
	acquireDur time.Duration
	// usage 是生图、改图读完响应时取的用量（生成的用量在 up.Stream 里），没有时为 nil。
	usage *upstream.Usage
}

// detail 生成详情 JSON。uerr 是最终失败原因，成功时为 nil；cost 是费用，没算时为 nil。流式要在读完后调用，时间点才完整。
func (t *trace) detail(c *call, uerr *store.UsageError, cost *store.UsageCost) json.RawMessage {
	raw, err := json.Marshal(t.usageDetail(c, uerr, cost))
	if err != nil {
		slog.Error("用量详情序列化失败", "err", err)
		return nil
	}
	return raw
}

// usageDetail 是 detail 序列化之前的详情。
func (t *trace) usageDetail(c *call, uerr *store.UsageError, cost *store.UsageCost) store.UsageDetail {
	d := store.UsageDetail{
		Timings: &store.UsageTimings{
			KeyWaitMs:      t.keyWaitMs(),
			CooldownWaitMs: t.cooldownWaitMs(),
			AcquireMs:      ms(c.acquireDur),
		},
		Attempts:    t.attempts,
		Error:       uerr,
		Cost:        cost,
		Affinity:    t.affinity,
		Request:     t.request,
		RequestBody: t.requestBody,

		StopReason:         t.stopReason,
		UpstreamStopReason: t.upstreamStop,
		ReasoningRemoved:   t.reasoningRemoved,
		Replayed:           t.replayed,
		Image:              t.image,
	}
	// 账号检测的租约不占并发名额（Limit 为 0），不记并发占用。
	if c.lease.Limit > 0 {
		d.Slot = &store.UsageSlot{InUse: c.lease.InUse, Limit: c.lease.Limit}
	}
	if t.client != "" || c.up != nil {
		d.Transport = &store.UsageTransport{Client: t.client}
	}
	if c.up != nil {
		d.Transport.Upstream = c.up.Proto
		d.Transport.Reused, d.Transport.Incremental = c.up.Reused, c.up.Incremental
		if conn := c.up.Conn; !conn.SentAt.IsZero() {
			d.Timings.ConnReused = &conn.Reused
			d.Timings.ConnMs = ms(conn.Wait)
			d.Timings.SentMs = offset(t.start, conn.SentAt)
		}
		d.Timings.HeaderMs = offset(t.start, c.up.HeaderAt)
		d.ResponseID = c.up.RequestID
		if st := c.up.Stream; st != nil {
			d.Timings.FirstTextMs = offset(t.start, st.FirstTokenAt())
			if gap := st.MaxGap(); gap > 0 {
				d.Timings.MaxGapMs = ms(gap)
			}
		}
	}
	return d
}

// lostLast 返回最后一次尝试上游已经响应、交给客户端之前读取失败时的那次尝试（见 lost），否则为 nil。
func (t *trace) lostLast() *call {
	if n := len(t.attempts); t.lost != nil && n > 0 && t.attempts[n-1].Try == t.lost.try {
		return t.lost
	}
	return nil
}

func ms(d time.Duration) *int64 {
	v := d.Milliseconds()
	return &v
}

// offset 返回 at 距 start 的毫秒数，at 为零值时返回 nil。
func offset(start, at time.Time) *int64 {
	if at.IsZero() {
		return nil
	}
	return ms(at.Sub(start))
}
