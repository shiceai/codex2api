package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/pool"
)

// 后台额度刷新：按 Policy.QuotaRefresh 的间隔给每个启用账号查一次额度（getUsageLimits：订阅、credit 用量），
// 每 modelsInterval 刷新一次模型目录（ListAvailableModels）。刷新后重新加载号池，选号按新额度避让，
// 并解除已经恢复的额度耗尽冷却。
const (
	quotaTick        = time.Minute
	modelsInterval   = 6 * time.Hour
	quotaCallTimeout = 30 * time.Second
	// quotaAccountGap 是同一轮里两个账号之间的间隔，避免一起打到上游。
	quotaAccountGap = 2 * time.Second
)

// quotaRefresher 是后台刷新协程的状态，只在协程里访问。
type quotaRefresher struct {
	cancel context.CancelFunc
	done   chan struct{}
	// task 记每轮刷新的结果（运维页的后台任务），可为 nil。
	task *ops.Task
	// models、usage 记每个账号上次尝试的时间（失败也算）：失败后等满一个间隔再试，不每分钟重试。
	models map[int64]time.Time
	usage  map[int64]time.Time
}

func newQuotaRefresher() *quotaRefresher {
	return &quotaRefresher{models: map[int64]time.Time{}, usage: map[int64]time.Time{}}
}

// StartQuotaRefresh 启动后台额度刷新，Close 时停止。只调用一次，在 Reload 之后。task 记每轮刷新的结果，可为 nil。
func (r *Relay) StartQuotaRefresh(task *ops.Task) {
	ctx, cancel := context.WithCancel(context.Background())
	q := newQuotaRefresher()
	q.cancel, q.done, q.task = cancel, make(chan struct{}), task
	syncQuotaTask(task, r.Policy().QuotaRefresh)
	task.SetNext(time.Now().Add(quotaTick))
	r.quota = q
	go func() {
		defer close(q.done)
		t := time.NewTicker(quotaTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.refreshQuotas(ctx, q)
				q.task.SetNext(time.Now().Add(quotaTick))
			}
		}
	}()
}

// stopQuotaRefresh 停止后台刷新并等它退出，ctx 到期则不再等。
func (r *Relay) stopQuotaRefresh(ctx context.Context) {
	q := r.quota
	if q == nil {
		return
	}
	q.cancel()
	select {
	case <-q.done:
	case <-ctx.Done():
	}
}

// refreshQuotas 刷新到期的账号。间隔为 0 时不刷新。这一轮刷新了账号时记进 q.task：有账号失败记为失败。
func (r *Relay) refreshQuotas(ctx context.Context, q *quotaRefresher) {
	interval := r.Policy().QuotaRefresh
	syncQuotaTask(q.task, interval)
	if interval <= 0 {
		return
	}
	// 封禁后全池暂停期间不碰上游。
	if r.PoolPause() != nil {
		return
	}
	var (
		changed     bool
		done        func(string, error)
		total, fail int
		lastErr     error
	)
	finish := func() {
		if done == nil {
			return
		}
		note := fmt.Sprintf("刷新 %d 个账号", total)
		var err error
		if fail > 0 {
			err = fmt.Errorf("%d 个账号失败，最近一个：%w", fail, lastErr)
		}
		done(note, err)
	}
	defer finish()
	for _, a := range r.pool.Accounts() {
		now := time.Now()
		models := due(now, a.ModelsRefreshedAt, q.models[a.ID], stagger(modelsInterval, a.ID))
		usage := due(now, a.SubscriptionCheckedAt, q.usage[a.ID], stagger(interval, a.ID))
		if !models && !usage {
			continue
		}
		if done == nil {
			done = q.task.Begin()
		} else {
			select {
			case <-ctx.Done():
				return
			case <-time.After(quotaAccountGap):
			}
		}
		if models {
			q.models[a.ID] = now
		}
		if usage {
			q.usage[a.ID] = now
		}
		ok, err := r.refreshAccountQuota(ctx, a, models, usage)
		if ok {
			changed = true
		}
		total++
		if err != nil {
			fail++
			lastErr = fmt.Errorf("账号 #%d %w", a.ID, err)
		}
		if ctx.Err() != nil {
			return
		}
	}
	if changed {
		r.reloadAndReconcile(ctx)
		r.emit(Event{Type: EventQuotaRefreshed})
	}
}

// syncQuotaTask 按刷新间隔更新运维页后台任务的间隔和停用状态（间隔为 0 是关了后台刷新）。
func syncQuotaTask(task *ops.Task, interval time.Duration) {
	task.SetInterval(interval)
	if interval <= 0 {
		task.SetDisabled("已关闭后台刷新额度（设置 → 账号调度）")
	} else {
		task.SetDisabled("")
	}
}

// refreshAccountQuota 刷新一个账号的模型目录和（或）额度，返回是否有写库；err 是第一个失败的原因（已记日志）。
func (r *Relay) refreshAccountQuota(ctx context.Context, a *pool.Account, models, usage bool) (changed bool, failure error) {
	ctx, cancel := context.WithTimeout(ctx, quotaCallTimeout)
	defer cancel()
	log := slog.With("account_id", a.ID)
	fail := func(what string, err error) {
		if failure == nil {
			failure = fmt.Errorf("%s：%w", what, err)
		}
	}
	cred := a.Credential()
	if models {
		list, err := r.client.ListModels(ctx, a.ProxyURL, cred)
		switch {
		case err != nil:
			log.WarnContext(ctx, "后台刷新模型目录失败", "err", err)
			fail("取模型目录失败", err)
		case len(list) == 0:
			// 空目录会让账号变成"放行任何模型"，不覆盖
		default:
			if err := r.store.UpdateAccountModels(ctx, a.ID, kiro.MarshalModels(list)); err != nil {
				log.ErrorContext(ctx, "保存模型目录失败", "err", err)
				fail("保存模型目录失败", err)
			} else {
				log.DebugContext(ctx, "已刷新模型目录", "models", len(list))
				changed = true
			}
		}
	}
	if usage {
		u, err := r.client.UsageLimits(ctx, a.ProxyURL, cred)
		if err != nil {
			log.WarnContext(ctx, "后台刷新额度失败", "err", err)
			fail("查额度失败", err)
			return changed, failure
		}
		if err := r.store.SetAccountSubscription(ctx, a.ID, kiro.MarshalUsageLimits(u)); err != nil {
			log.ErrorContext(ctx, "保存额度失败", "err", err)
			fail("保存额度失败", err)
			return changed, failure
		}
		changed = true
		cr, _ := u.Credits(time.Now())
		log.DebugContext(ctx, "已刷新额度", "subscription", u.Subscription(), "used", cr.Used, "limit", cr.Limit)
		if t := pool.PlanTier(u.Subscription()); t != "" && a.Tier() != "" && t != a.Tier() {
			log.InfoContext(ctx, "账号套餐变化", "subscription", u.Subscription())
		}
	}
	return changed, failure
}

// reloadAndReconcile 在模型目录（额度）落库后重新加载号池，并解除已经恢复的额度耗尽冷却。
func (r *Relay) reloadAndReconcile(ctx context.Context) {
	if err := r.pool.Reload(ctx); err != nil {
		slog.ErrorContext(ctx, "刷新号池失败", "err", err)
		return
	}
	r.pool.ReconcileCooldowns(ctx)
}

// due 判断距上次（库里记的时间和本进程上次尝试的时间取较晚者）是否已过 every。
func due(now time.Time, lastMs int64, attempted time.Time, every time.Duration) bool {
	last := time.UnixMilli(lastMs)
	if attempted.After(last) {
		last = attempted
	}
	return now.Sub(last) >= every
}

// stagger 按账号 ID 把间隔固定地错开 ±10%，同时导入的账号不会每次都挤在同一分钟刷新。
func stagger(interval time.Duration, accountID int64) time.Duration {
	h := uint64(accountID) * 0x9E3779B97F4A7C15
	frac := float64(h>>11) / float64(1<<53) // [0, 1)
	return time.Duration(float64(interval) * (0.9 + 0.2*frac))
}
