package relay

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 点数续用：账号有付费点数时，套餐额度用完后上游改扣点数接着服务（见 upstream.Credits）。账号开了点数续用时号池照常
// 派请求（排在别的账号后面），没开时到重置为止不派。点数随额度刷新、随生成请求的响应头更新；扣点数放行的请求记进用量
// （额度预测不算它）。开了点数续用的账号收到额度用完的拒绝时（点数可能刚用完，或上游不让用），在后台重查一次额度：
// 查到点数还能用就解除冷却（见 pool.ReconcileCooldowns），同一个账号最多每 creditRecheckGap 查一次，上游一直拒绝时不会
// 反复撞。

// creditRecheckGap 是同一个账号两次重查点数的最短间隔（测试里改短）。
var creditRecheckGap = 5 * time.Minute

// creditRechecks 记各账号上次重查点数的时间，wg 等后台的重查做完（Close 时）。
type creditRechecks struct {
	mu   sync.Mutex
	last map[int64]time.Time
	wg   sync.WaitGroup
}

func newCreditRechecks() *creditRechecks {
	return &creditRechecks{last: map[int64]time.Time{}}
}

// due 判断这个账号这次要不要重查，要的话记下时间。
func (c *creditRechecks) due(accountID int64, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, ok := c.last[accountID]; ok && now.Sub(last) < creditRecheckGap {
		return false
	}
	c.last[accountID] = now
	return true
}

// close 等后台的重查做完，ctx 到期则不再等。
func (c *creditRechecks) close(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// SupportsCredits 报告上游适配有没有付费点数（实现了 upstream.CreditReporter）：有时账号才有点数续用的开关。
func (r *Relay) SupportsCredits() bool {
	_, ok := r.up.(upstream.CreditReporter)
	return ok
}

// RecheckCredits 查一次账号的额度（连同点数）并落库，重新加载号池、解除已经恢复的额度冷却。开点数续用时调用：套餐额度
// 已经用完的账号据此马上接着用。查不到只记日志。
func (r *Relay) RecheckCredits(ctx context.Context, a *store.Account) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaCallTimeout)
	defer cancel()
	if _, _, err := r.refreshAccount(ctx, a, upstream.PartQuota, false); err != nil {
		slog.WarnContext(ctx, "查点数失败", "account_id", a.ID, "err", err)
	}
	r.reloadAndReconcile(ctx)
}

// recheckCredits 在开了点数续用的账号收到额度用完的拒绝后，在后台重查一次额度（同一个账号有间隔，见文件头）。
func (r *Relay) recheckCredits(ctx context.Context, a *pool.Account) {
	if !a.UseCredits || !r.SupportsCredits() || !r.creditRechecks.due(a.ID, time.Now()) {
		return
	}
	r.creditRechecks.wg.Add(1)
	go func() {
		defer r.creditRechecks.wg.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaCallTimeout)
		defer cancel()
		if _, err := r.refreshAccountQuota(ctx, a, upstream.PartQuota); err != nil {
			return
		}
		r.reloadAndReconcile(ctx)
		for _, c := range r.pool.Accounts() {
			if c.ID == a.ID {
				slog.InfoContext(ctx, "额度用完后重查了点数", "account_id", a.ID, "usable", c.OnCredits())
			}
		}
	}()
}
