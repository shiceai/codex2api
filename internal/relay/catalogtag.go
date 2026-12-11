package relay

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 按版本标记刷新模型目录：上游在生成响应里报了目录的版本标记（upstream.Call.ModelsTag），和账号记的（取目录时一起
// 拿到的）不同时，说明这个账号的目录变了（如上游上了新模型），在后台刷新它的目录，不等定时刷新。
//   - 同一个账号同一个标记只触发一次：刷新后目录的标记可能还和响应里的不一样，不反复刷；刷新失败时忘掉这个标记，
//     之后的响应再报时重试。
//   - 同一个账号最多每 catalogTagGap 刷新一次，来得太勤的等到时间再刷。
//   - 一批账号刷新完后重新加载一次号池。

// catalogTagGap 是同一个账号两次按标记刷新的最短间隔（测试里改短）。
var catalogTagGap = time.Minute

const catalogTagTimeout = 30 * time.Second

// catalogTags 是按版本标记刷新的状态和后台协程。
type catalogTags struct {
	mu      sync.Mutex
	seen    map[int64]string    // 各账号上次触发刷新的标记
	pending map[int64]bool      // 等着刷新的账号
	last    map[int64]time.Time // 各账号上次刷新的时间
	wake    chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
}

func newCatalogTags() *catalogTags {
	return &catalogTags{seen: map[int64]string{}, pending: map[int64]bool{}, last: map[int64]time.Time{},
		wake: make(chan struct{}, 1), done: make(chan struct{})}
}

// observe 记下账号报的新标记，没见过时排队刷新。
func (c *catalogTags) observe(accountID int64, tag string) {
	c.mu.Lock()
	if c.seen[accountID] == tag {
		c.mu.Unlock()
		return
	}
	c.seen[accountID] = tag
	c.pending[accountID] = true
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// forget 忘掉账号触发刷新的标记（刷新失败时），之后再报时重新排队。
func (c *catalogTags) forget(accountID int64) {
	c.mu.Lock()
	delete(c.seen, accountID)
	c.mu.Unlock()
}

// take 取出到时间可以刷新的账号（按 ID 升序），记下刷新时间；wait 是还没到时间的账号最早还要等多久，没有时为 0。
func (c *catalogTags) take(now time.Time) (due []int64, wait time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.pending {
		if since := now.Sub(c.last[id]); since < catalogTagGap {
			if w := catalogTagGap - since; wait == 0 || w < wait {
				wait = w
			}
			continue
		}
		delete(c.pending, id)
		c.last[id] = now
		due = append(due, id)
	}
	slices.Sort(due)
	return due, wait
}

// noteModelsTag 在生成响应报的目录版本标记和账号记的不同时排队刷新这个账号的目录。
func (r *Relay) noteModelsTag(a *pool.Account, tag string) {
	if tag == "" || tag == a.ModelsTag {
		return
	}
	r.catalogTags.observe(a.ID, tag)
}

// startCatalogTags 启动按版本标记刷新的后台协程，Close 时停止。
func (r *Relay) startCatalogTags() {
	ctx, cancel := context.WithCancel(context.Background())
	c := r.catalogTags
	c.cancel = cancel
	go func() {
		defer close(c.done)
		var timer <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
			case <-timer:
			}
			due, wait := c.take(time.Now())
			if len(due) > 0 {
				r.refreshTagged(ctx, due)
			}
			timer = nil
			if wait > 0 {
				timer = time.After(wait)
			}
		}
	}()
}

// stopCatalogTags 停止后台协程并等它退出，ctx 到期则不再等。
func (r *Relay) stopCatalogTags(ctx context.Context) {
	c := r.catalogTags
	if c.cancel == nil {
		return
	}
	c.cancel()
	select {
	case <-c.done:
	case <-ctx.Done():
	}
}

// refreshTagged 刷新这些账号的模型目录（不在号池里的跳过），有写库时重新加载号池。封禁后全池暂停期间不碰上游。
func (r *Relay) refreshTagged(ctx context.Context, ids []int64) {
	if r.PoolPause() != nil {
		return
	}
	changed := false
	for _, a := range r.pool.Accounts() {
		if !slices.Contains(ids, a.ID) {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, catalogTagTimeout)
		snap, ok, err := r.refreshAccount(cctx, a.Account, upstream.PartModels, false)
		cancel()
		if err != nil {
			r.catalogTags.forget(a.ID)
			slog.WarnContext(ctx, "模型目录有新版本，刷新失败", "account_id", a.ID, "err", err)
			continue
		}
		changed = changed || ok
		slog.InfoContext(ctx, "模型目录有新版本，已刷新", "account_id", a.ID, "models", len(snap.Models))
	}
	if changed {
		r.reloadAndReconcile(ctx)
	}
}
