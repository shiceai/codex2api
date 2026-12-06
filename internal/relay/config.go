package relay

import (
	"github.com/shiceai/codex2api/internal/pool"
)

// runtimeConfig 是执行层的运行时配置：管理端可调的调度与容错策略。快照不可变，修改时复制一份、整体替换
// （见 updateConfig）。
//
// 一次请求开始时取一份快照、全程用它，中途改设置不会让同一个请求前后不一致：比如空闲断开用的时长和用量里记的不一样。
// 后台任务（额度刷新）每次执行时取最新的。
type runtimeConfig struct {
	policy Policy
}

// config 返回当前的运行时配置快照，只读。
func (r *Relay) config() *runtimeConfig {
	return r.cfg.Load()
}

// updateConfig 复制当前快照、用 fn 修改后整体替换。修改串行执行，fn 在锁内运行。
func (r *Relay) updateConfig(fn func(*runtimeConfig)) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	next := *r.cfg.Load()
	fn(&next)
	r.cfg.Store(&next)
}

// SetWarmup 设置新号预热与请求节奏，立即生效（透传到号池）。
func (r *Relay) SetWarmup(c pool.WarmupConfig) {
	r.pool.SetWarmup(c)
}
