package relay

import (
	"strconv"
	"time"

	"github.com/shiceai/codex2api/internal/promptcache"
)

// 提示缓存的模拟（见 internal/promptcache）：开着时（设置 → 价格 → 用量口径，默认开），Claude 模型的请求按官方规则
// 算出缓存读写，报给下游、记进用量，费用按缓存读写的单价算。缓存表按下游 API Key 分开；账号检测、系统提示测量不模拟。
// 上游开始返回（流式第一个事件、非流式整段）后才写入缓存表，失败的不写。

// SetSimulateCache 开关提示缓存的模拟，立即生效。
func (r *Relay) SetSimulateCache(on bool) {
	r.cacheOn.Store(on)
}

// PromptCache 返回模拟用的缓存表（启动时读回、关停时存盘）。
func (r *Relay) PromptCache() *promptcache.Cache {
	return r.promptCache
}

// planCache 算这次请求的模拟结果并设到上游请求上；不模拟时返回 nil。model 是发给上游的模型 ID。
func (r *Relay) planCache(req Request, model string, now time.Time) *promptcache.Plan {
	if !r.cacheOn.Load() || req.APIKeyID <= 0 || req.Messages == nil || !promptcache.IsClaude(model) {
		return nil
	}
	p := r.promptCache.Plan(strconv.FormatInt(req.APIKeyID, 10), model, req.Messages, now)
	if p != nil {
		req.built.SetCacheShares(p.Shares())
	}
	return p
}
