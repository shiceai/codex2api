package relay

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 自动使用额度重置卡：后台每分钟看一轮号池里的账号（号池暂停期间不看）。开了自动使用（账号单独开关，没设时按
// Policy.ResetCreditAuto.Enabled）、有可用重置卡的账号，满足下面任一条就用一张，先用最早到期的：
//   - 卡快到期：卡在 Lead 内到期，并且账号共用的额度窗口有用过的（全满时上游不扣卡，用了也白用）。
//   - 长周期额度用完：账号共用的窗口（不限模型的）里周期最长的那个，剩余不超过 MaxRemaining 或到了调度上限，
//     并且离它自己重置还超过 resetAutoNearReset。按这条用过一张后，要看到这个窗口恢复（不再算用完）才会再按这条用：
//     额度没刷新过来时不会接连用掉几张。
//
// 卡的明细（到期时间）向上游查，只放在内存里，重启后重查：张数变了、超过 resetAutoRelist、上游说卡没了时重查。
// 用卡走 UseResetCredit（同一个账号一次一张，用完刷新额度、重载号池、解除已经恢复的额度冷却）。结果没确认
// （超时、断线）时过 resetAutoRetry 再用同一个幂等键试，不会多扣；上游说额度没用掉时刷新额度，这张卡 resetAutoSkip
// 内不再试。查过卡或用过卡的一轮记进运维页的后台任务；用掉了卡发 EventResetCreditUsed。
const (
	resetAutoTick = time.Minute
	// resetAutoRelist 是卡的明细多久重查一次（到期时间不会变，主要是发现新发的卡）。
	resetAutoRelist = 6 * time.Hour
	// resetAutoListRetry 是查卡失败后多久再查。
	resetAutoListRetry = 10 * time.Minute
	// resetAutoRetry 是用卡失败（结果没确认）后多久再试同一张卡。
	resetAutoRetry = 5 * time.Minute
	// resetAutoSkip 是上游说额度没用掉后这张卡多久不再试。
	resetAutoSkip = 30 * time.Minute
	// resetAutoNearReset：长周期窗口这么快就会自己重置时，不为它用卡。
	resetAutoNearReset = time.Hour
)

// resetAutoGap 是同一轮里两次上游请求之间的间隔（测试里改小）。
var resetAutoGap = 2 * time.Second

// ResetCreditAuto 是自动使用额度重置卡的设置。
type ResetCreditAuto struct {
	// Enabled 是全局开关，账号可单独开关（store.Account.AutoResetCredits）。
	Enabled bool
	// MaxRemaining 是长周期额度剩余不超过多少（0～1）时用卡，0 表示用完才用。
	MaxRemaining float64
	// Lead 是卡到期前多久用掉它，0 表示不按到期用。
	Lead time.Duration
}

// 自动用卡按的规则（见 Event.Rule）。
const (
	ResetRuleQuota  = "quota"  // 长周期额度用完
	ResetRuleExpiry = "expiry" // 卡快到期
)

// AutoResetOn 报告账号是否自动使用重置卡：账号单独设了按账号的，没设按全局。
func AutoResetOn(a *store.Account, set ResetCreditAuto) bool {
	if a.AutoResetCredits != nil {
		return *a.AutoResetCredits
	}
	return set.Enabled
}

// resetAuto 是后台自动用卡协程的状态。
type resetAuto struct {
	cancel context.CancelFunc
	done   chan struct{}
	task   *ops.Task
	// mu 保护 accounts，一轮在锁里跑完。
	mu       sync.Mutex
	accounts map[int64]*autoAccount
}

func newResetAuto(task *ops.Task) *resetAuto {
	return &resetAuto{task: task, accounts: map[int64]*autoAccount{}}
}

// autoAccount 是一个账号的自动用卡状态，只在内存里。
type autoAccount struct {
	// credits 是查到的可用的卡，按到期时间先后（不过期的排后）；listed 是查卡时上游给的可用张数。
	credits []upstream.ResetCredit
	listed  int
	// listedAt 是上次查到卡的时间，listTried 是上次查卡的时间（失败也算）。
	listedAt  time.Time
	listTried time.Time
	// waitRecover：按长周期额度用了卡，要看到这个窗口恢复才再按这条用。
	waitRecover bool
	// keys 是结果没确认的用卡请求的幂等键（按卡），notBefore 是各卡下次能试的时间。
	keys      map[string]string
	notBefore map[string]time.Time
}

func (ra *resetAuto) state(id int64) *autoAccount {
	st := ra.accounts[id]
	if st == nil {
		st = &autoAccount{keys: map[string]string{}, notBefore: map[string]time.Time{}}
		ra.accounts[id] = st
	}
	return st
}

// StartResetAuto 启动后台自动用卡，Close 时停止。只调用一次，在 Reload 之后。task 记用卡的结果，可为 nil。
func (r *Relay) StartResetAuto(task *ops.Task) {
	ctx, cancel := context.WithCancel(context.Background())
	ra := newResetAuto(task)
	ra.cancel, ra.done = cancel, make(chan struct{})
	task.SetInterval(resetAutoTick)
	task.SetNext(time.Now().Add(resetAutoTick))
	r.resetAuto = ra
	go func() {
		defer close(ra.done)
		t := time.NewTicker(resetAutoTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.autoResetRound(ctx, ra)
				ra.task.SetNext(time.Now().Add(resetAutoTick))
			}
		}
	}()
}

// stopResetAuto 停止后台自动用卡并等它退出，ctx 到期则不再等。
func (r *Relay) stopResetAuto(ctx context.Context) {
	ra := r.resetAuto
	if ra == nil {
		return
	}
	ra.cancel()
	select {
	case <-ra.done:
	case <-ctx.Done():
	}
}

// autoSummary 汇总一轮：有上游请求时开始记运维页的这一轮，两次上游请求之间隔开 resetAutoGap。
type autoSummary struct {
	task         *ops.Task
	done         func(string, error)
	listed, used int
	fails        int
	lastErr      error
	reload       bool
}

// pace 在发上游请求前调用：第一次开始记这一轮，之后等 resetAutoGap；ctx 取消时返回 false。
func (s *autoSummary) pace(ctx context.Context) bool {
	if s.done == nil {
		s.done = s.task.Begin()
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(resetAutoGap):
		return true
	}
}

func (s *autoSummary) fail(id int64, what string, err error) {
	s.fails++
	s.lastErr = fmt.Errorf("账号 #%d %s：%w", id, what, err)
}

func (s *autoSummary) finish() {
	if s.done == nil {
		return
	}
	note := fmt.Sprintf("查卡 %d 个账号，用卡 %d 张", s.listed, s.used)
	var err error
	if s.fails > 0 {
		err = fmt.Errorf("%d 次失败，最近一次：%w", s.fails, s.lastErr)
	}
	s.done(note, err)
}

// autoResetRound 是后台的一轮。
func (r *Relay) autoResetRound(ctx context.Context, ra *resetAuto) {
	ra.mu.Lock()
	defer ra.mu.Unlock()
	if !r.SupportsResetCredits() {
		ra.task.SetDisabled("上游没有额度重置卡")
		return
	}
	set := r.Policy().ResetCreditAuto
	var on []*pool.Account
	for _, a := range r.pool.Accounts() {
		if AutoResetOn(a.Account, set) {
			on = append(on, a)
		}
	}
	// 不再自动用卡的账号（关了、停用、删了）丢掉状态。
	for id := range ra.accounts {
		if !slices.ContainsFunc(on, func(a *pool.Account) bool { return a.ID == id }) {
			delete(ra.accounts, id)
		}
	}
	if len(on) == 0 {
		ra.task.SetDisabled("没开自动使用重置卡，也没有账号单独开")
		return
	}
	ra.task.SetDisabled("")
	if r.PoolPause() != nil {
		return
	}
	sum := autoSummary{task: ra.task}
	defer sum.finish()
	for _, a := range on {
		if !r.autoResetAccount(ctx, a, ra.state(a.ID), set, &sum) {
			return
		}
	}
	if sum.reload {
		r.reloadAndReconcile(ctx)
	}
}

// autoResetAccount 看一个账号这一轮要不要用卡，要用就用；ctx 取消时返回 false。
func (r *Relay) autoResetAccount(ctx context.Context, a *pool.Account, st *autoAccount, set ResetCreditAuto, sum *autoSummary) bool {
	now := time.Now()
	long := longWindow(a.Quota())
	low := long != nil && quotaLow(*long, a.QuotaSettings[long.Name].Limit, set.MaxRemaining, now)
	if !low {
		st.waitRecover = false
	}
	n := 0
	if a.ResetCredits != nil {
		n = *a.ResetCredits
	}
	if n == 0 {
		st.credits, st.listed, st.listedAt = nil, 0, time.Time{}
		return true
	}
	// 明细没查过、过时或张数对不上时重查（查卡失败后隔一阵再查）。
	if st.listedAt.IsZero() || st.listed != n || now.Sub(st.listedAt) >= resetAutoRelist {
		if !st.listTried.IsZero() && now.Sub(st.listTried) < resetAutoListRetry {
			return true
		}
		if !sum.pace(ctx) {
			return false
		}
		st.listTried = time.Now()
		sum.listed++
		credits, available, err := r.ResetCredits(ctx, a.Account)
		if err != nil {
			slog.WarnContext(ctx, "自动用卡：查卡失败", "account_id", a.ID, "err", err)
			sum.fail(a.ID, "查卡", err)
			return ctx.Err() == nil
		}
		st.setCredits(credits, available, st.listTried)
		// 查到的张数已落库，号池里的还是旧的：这一轮完了重载，下一轮不会因为对不上再查。
		if available != n {
			sum.reload = true
		}
	}
	rule, picked := st.pick(a, set, long, low, now)
	if picked == nil {
		return true
	}
	// 复制一份：用掉后 forget 会改 st.credits，指针会指到别的卡上。
	c := *picked
	key := st.keys[c.ID]
	if key == "" {
		key = newResetKey()
		st.keys[c.ID] = key
	}
	if !sum.pace(ctx) {
		return false
	}
	log := slog.With("account_id", a.ID, "credit_id", c.ID, "rule", rule)
	outcome, err := r.UseResetCredit(ctx, a.Account, key, c.ID)
	switch {
	case errors.Is(err, ErrResetBusy):
		// 管理端正在给这个账号手动用卡，下一轮再看。
	case err != nil:
		st.notBefore[c.ID] = time.Now().Add(resetAutoRetry)
		sum.fail(a.ID, "用卡", err)
	case outcome == upstream.ResetDone || outcome == upstream.ResetAlreadyUsed:
		log.InfoContext(ctx, "自动用卡：已重置额度", "outcome", outcome)
		st.forget(c.ID)
		st.waitRecover = true
		sum.used++
		r.emit(Event{Type: EventResetCreditUsed, AccountID: a.ID, Credit: c.Title, Rule: rule})
	case outcome == upstream.ResetNoCredit:
		// 卡已经不能用了（用掉、过期）：下一轮重查。
		log.InfoContext(ctx, "自动用卡：上游说这张卡不能用了")
		st.forget(c.ID)
		st.listedAt, st.listTried = time.Time{}, time.Time{}
	default:
		// 额度没用掉（本地的额度过时了）：刷新额度，这张卡过一阵再试。
		log.InfoContext(ctx, "自动用卡：额度没用掉，没有扣卡", "outcome", outcome)
		delete(st.keys, c.ID)
		st.notBefore[c.ID] = time.Now().Add(resetAutoSkip)
		qctx, cancel := context.WithTimeout(ctx, quotaCallTimeout)
		_, changed, err := r.refreshAccount(qctx, a.Account, upstream.PartQuota, false)
		cancel()
		if err != nil {
			log.WarnContext(ctx, "自动用卡：刷新额度失败", "err", err)
		}
		sum.reload = sum.reload || changed
	}
	return ctx.Err() == nil
}

// setCredits 记下查到的卡：只留可用、没过期的，按到期时间先后排（不过期的排后）。
func (st *autoAccount) setCredits(credits []upstream.ResetCredit, available int, at time.Time) {
	st.credits = st.credits[:0]
	for _, c := range credits {
		if c.Status == upstream.ResetCreditAvailable && (c.ExpiresAt.IsZero() || c.ExpiresAt.After(at)) {
			st.credits = append(st.credits, c)
		}
	}
	slices.SortStableFunc(st.credits, func(x, y upstream.ResetCredit) int {
		switch {
		case x.ExpiresAt.IsZero() || y.ExpiresAt.IsZero():
			return boolCmp(x.ExpiresAt.IsZero(), y.ExpiresAt.IsZero())
		default:
			return x.ExpiresAt.Compare(y.ExpiresAt)
		}
	})
	st.listed, st.listedAt = available, at
}

// boolCmp 按 false 在前比较。
func boolCmp(x, y bool) int {
	switch {
	case x == y:
		return 0
	case x:
		return 1
	default:
		return -1
	}
}

// forget 去掉用掉（或已经不能用）的卡。
func (st *autoAccount) forget(id string) {
	delete(st.keys, id)
	delete(st.notBefore, id)
	before := len(st.credits)
	st.credits = slices.DeleteFunc(st.credits, func(c upstream.ResetCredit) bool { return c.ID == id })
	if len(st.credits) < before && st.listed > 0 {
		st.listed--
	}
}

// pick 挑这一轮要用的卡：快到期的先用（它马上作废），否则长周期额度用完时用最早到期的。没有要用的返回 nil。
func (st *autoAccount) pick(a *pool.Account, set ResetCreditAuto, long *upstream.QuotaWindow, low bool, now time.Time) (string, *upstream.ResetCredit) {
	var usable []*upstream.ResetCredit
	for i := range st.credits {
		c := &st.credits[i]
		if (c.ExpiresAt.IsZero() || c.ExpiresAt.After(now)) && !now.Before(st.notBefore[c.ID]) {
			usable = append(usable, c)
		}
	}
	if len(usable) == 0 {
		return "", nil
	}
	if set.Lead > 0 && quotaUsed(a.Quota()) {
		for _, c := range usable {
			if !c.ExpiresAt.IsZero() && c.ExpiresAt.Sub(now) <= set.Lead {
				return ResetRuleExpiry, c
			}
		}
	}
	if low && !st.waitRecover && (long.Reset.IsZero() || long.Reset.Sub(now) > resetAutoNearReset) {
		return ResetRuleQuota, usable[0]
	}
	return "", nil
}

// longWindow 返回账号共用的窗口（不限模型的）里周期最长的，同样长的取剩余最少的；没有知道周期的共用窗口时返回 nil。
func longWindow(windows []upstream.QuotaWindow) *upstream.QuotaWindow {
	var long *upstream.QuotaWindow
	for i := range windows {
		w := &windows[i]
		if len(w.Models) > 0 || w.Period <= 0 {
			continue
		}
		if long == nil || w.Period > long.Period || (w.Period == long.Period && w.Remaining < long.Remaining) {
			long = w
		}
	}
	return long
}

// quotaLow 报告窗口是否算用完：剩余不超过 maxRemaining，或到了调度上限 limit（已用百分比，0 为没设）。
// 过了重置时间的不算（额度多半已经恢复，只是还没刷新）。
func quotaLow(w upstream.QuotaWindow, limit int, maxRemaining float64, now time.Time) bool {
	if !w.Reset.IsZero() && !now.Before(w.Reset) {
		return false
	}
	return w.Remaining <= maxRemaining+1e-9 || w.Capped(limit, now)
}

// quotaUsed 报告账号共用的窗口有没有用过的（剩余不满）。
func quotaUsed(windows []upstream.QuotaWindow) bool {
	for _, w := range windows {
		if len(w.Models) == 0 && w.Remaining < 1 {
			return true
		}
	}
	return false
}

// newResetKey 生成用卡的幂等键（UUID v4，同官方客户端）。
func newResetKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
