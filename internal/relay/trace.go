package relay

import (
	"encoding/json"
	"log/slog"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

// trace 记录一次生成请求的过程：每次换号尝试的结果，最终写进用量记录的详情（store.UsageDetail）。
type trace struct {
	start    time.Time
	attempts []store.UsageAttempt
	affinity *store.UsageAffinity
	// cooldownWait 是这次请求等冷却的累计时长（见 waitCooldown）。
	cooldownWait time.Duration
	// request、requestBody 是失败请求的结构摘要和正文保存结果（见 recordFailure），成功时为空。
	request     *store.UsageRequestSummary
	requestBody string
	// systemTokens 是从输入里扣掉的 Kiro 系统提示（见 overhead.go）。
	systemTokens int64
	// inputEstimate 是本地估算的输入（只在输入按上下文占用折算时有），记进详情对照用。
	inputEstimate int64
	// cache 是提示缓存的模拟结果（见 promptcache.go），没模拟时为 nil。
	cache *store.UsageCache
	// webSearch 是联网搜索（见 kiro.Client.WebSearch），不是搜索时为 nil。
	webSearch *store.UsageWebSearch
	// stopReason、upstreamStop 是回给客户端的结束原因和 Kiro 的原始值（见 kiro.Usage），上游没完整返回时为空。
	stopReason, upstreamStop string
}

// cooldownWaitMs 返回等冷却的累计毫秒数，没等过时为 nil。
func (t *trace) cooldownWaitMs() *int64 {
	if t.cooldownWait <= 0 {
		return nil
	}
	return ms(t.cooldownWait)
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
	up         *kiro.Response
	acquireDur time.Duration
	// payload 是这次发给上游的请求体，失败时做请求摘要、保存正文用。
	payload []byte
}

// detail 生成详情 JSON。uerr 是最终失败原因，成功时为 nil；cost 是费用，没算时为 nil。流式要在读完后调用，时间点才完整。
func (t *trace) detail(c *call, uerr *store.UsageError, cost *store.UsageCost) json.RawMessage {
	d := store.UsageDetail{
		Timings: &store.UsageTimings{
			CooldownWaitMs: t.cooldownWaitMs(),
			AcquireMs:      ms(c.acquireDur),
		},
		Attempts:      t.attempts,
		Error:         uerr,
		Cost:          cost,
		Affinity:      t.affinity,
		Request:       t.request,
		RequestBody:   t.requestBody,
		SystemTokens:  t.systemTokens,
		InputEstimate: t.inputEstimate,
		Cache:         t.cache,
		WebSearch:     t.webSearch,

		StopReason:         t.stopReason,
		UpstreamStopReason: t.upstreamStop,
	}
	// 账号检测的租约不占并发名额（Limit 为 0），不记并发占用。
	if c.lease.Limit > 0 {
		d.Slot = &store.UsageSlot{InUse: c.lease.InUse, Limit: c.lease.Limit}
	}
	if c.up != nil {
		d.Timings.HeaderMs = offset(t.start, c.up.HeaderAt)
		d.Timings.FirstTextMs = offset(t.start, c.up.FirstTokenAt())
		if gap := c.up.MaxGap(); gap > 0 {
			d.Timings.MaxGapMs = ms(gap)
		}
		if c.up.Header != nil {
			d.ResponseID = c.up.Header.Get("X-Amzn-Requestid")
		}
	}
	raw, err := json.Marshal(d)
	if err != nil {
		slog.Error("用量详情序列化失败", "err", err)
		return nil
	}
	return raw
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
