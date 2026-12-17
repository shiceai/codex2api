package relay

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 被动额度：上游在生成请求的响应头里带了额度时（适配实现 upstream.QuotaReporter），顺带更新账号的额度，付费点数
// 也一样（适配实现 upstream.CreditReporter）。号池里马上换上（选号、避让按新额度）；库里按账号每分钟最多写一次（管理端
// 显示、重启后沿用），写库同时记下额度刷新时间，后台的主动刷新随之推迟。

// quotaHeaderPersistEvery 是同一个账号的被动额度最多多久落一次库。
const quotaHeaderPersistEvery = time.Minute

// quotaHeaderTimeout 是被动额度落一次库的时限。
const quotaHeaderTimeout = 10 * time.Second

// quotaHeaders 记各账号被动额度上次落库的时间，wg 等后台的写库做完（Close 时）。
type quotaHeaders struct {
	mu   sync.Mutex
	last map[int64]time.Time
	wg   sync.WaitGroup
}

func newQuotaHeaders() *quotaHeaders {
	return &quotaHeaders{last: map[int64]time.Time{}}
}

// due 判断这个账号这次要不要落库，要的话记下时间。
func (q *quotaHeaders) due(accountID int64, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if last, ok := q.last[accountID]; ok && now.Sub(last) < quotaHeaderPersistEvery {
		return false
	}
	q.last[accountID] = now
	return true
}

// close 等后台的写库做完，ctx 到期则不再等。
func (q *quotaHeaders) close(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// noteQuotaHeader 从生成请求的响应头取额度和付费点数（适配实现 upstream.CreditReporter 时），有的话换进号池，到时间
// 时在后台落库。返回这次是不是套餐额度用完、扣点数放行的（见 upstream.CreditReporter）。
func (r *Relay) noteQuotaHeader(ctx context.Context, a *pool.Account, h http.Header) (paid bool) {
	if len(h) == 0 {
		return false
	}
	now := time.Now()
	var snap store.AccountSnapshot
	var windows []upstream.QuotaWindow
	if rep, ok := r.up.(upstream.QuotaReporter); ok {
		if w, ok := rep.QuotaFromHeader(h, a.Quota(), now); ok {
			windows = w
			r.pool.SetQuota(a.ID, w)
			r.noteQuotaSamples(ctx, a.ID, w, now, true)
			snap.QuotaJSON = upstream.MarshalQuota(w)
		}
	}
	if rep, ok := r.up.(upstream.CreditReporter); ok {
		var c *upstream.Credits
		if c, paid = rep.CreditsFromHeader(h); c != nil {
			if old := a.Credits(); old == nil || *old != *c {
				r.pool.SetCredits(a.ID, c)
			}
			snap.CreditsJSON = upstream.MarshalCredits(c)
		}
	}
	if (snap.QuotaJSON == "" && snap.CreditsJSON == "") || !r.quotaHeaders.due(a.ID, now) {
		return paid
	}
	r.quotaHeaders.wg.Add(1)
	go func() {
		defer r.quotaHeaders.wg.Done()
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaHeaderTimeout)
		defer cancel()
		if err := r.store.UpdateAccountSnapshot(wctx, a.ID, snap, false); err != nil {
			slog.WarnContext(wctx, "保存响应头里的额度失败", "account_id", a.ID, "err", err)
			return
		}
		rem, _, _ := upstream.QuotaFor(windows, "")
		slog.DebugContext(wctx, "已按响应头更新额度", "account_id", a.ID, "windows", len(windows), "remaining", rem,
			"credits", snap.CreditsJSON != "")
	}()
	return paid
}
