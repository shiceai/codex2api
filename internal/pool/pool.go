// Package pool 是内存账号注册表：持有启用账号的快照，负责选号、账号 × 模型冷却和每账号并发上限。
//
// 快照在启动时和账号变更后从库整体重新加载（Reload），选号和列模型不读库。
// 冷却在内存里生效，同时写库，启动时读回（LoadCooldowns），重启不丢；
// 并发计数、瞬时限流的连续次数、轮询游标只在进程内存。多实例部署再引入共享存储。
package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// ErrNoAccount 表示当前没有可用账号。没有任何可调度账号时直接返回它；支持该模型的账号暂时都不可用
// （冷却、并发已满、本次请求已试过）时返回 *UnavailableError，errors.Is(err, ErrNoAccount) 也为真。
var ErrNoAccount = errors.New("pool: no available account")

// ErrModelNotFound 表示有可调度的账号，但没有一个账号的目录能解析出该模型。
var ErrModelNotFound = errors.New("pool: model not found")

// UnavailableError 表示支持该模型的账号暂时都不可用。
type UnavailableError struct {
	// RetryAt 是最早有账号冷却结束的时间；没有账号在冷却时为零值。
	RetryAt time.Time
	// Busy 表示至少有一个账号是因为并发已满被跳过的，等一等可能就有空位。
	Busy bool
	// preferBusy 表示要等的是优先账号的名额（严格粘性），别的账号可能有空位：等不到时改为临时借别的账号。
	preferBusy bool
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("pool: no available account (retry at %s, busy %v)", e.RetryAt.Format(time.RFC3339), e.Busy)
}

// Is 让 errors.Is(err, ErrNoAccount) 成立。
func (e *UnavailableError) Is(target error) bool { return target == ErrNoAccount }

// Concurrency 是账号没单独设置时的默认并发上限：按账号的套餐（Account.Tier，见 upstream.PlanLister）取 Plans 里的值，
// 没列到的套餐（含还没查到套餐的）用 Other。
type Concurrency struct {
	Plans map[string]int `json:"plans"`
	Other int            `json:"other"`
}

// For 返回某套餐的默认上限。
func (c Concurrency) For(plan string) int {
	if n := c.Plans[plan]; n > 0 {
		return n
	}
	return c.Other
}

// UniformConcurrency 返回所有套餐相同的默认上限。
func UniformConcurrency(n int) Concurrency {
	return Concurrency{Other: n}
}

// DefaultOtherConcurrency 是没列到的套餐的默认并发上限。
const DefaultOtherConcurrency = 5

// PlanConcurrency 返回生效的默认上限：适配列出的各套餐用 set.Plans 里设了的值，没设的用适配给的默认值；其他套餐用
// set.Other。set.Plans 里不是适配列出的套餐忽略。
func PlanConcurrency(plans []upstream.Plan, set Concurrency) Concurrency {
	c := Concurrency{Plans: make(map[string]int, len(plans)), Other: set.Other}
	for _, pl := range plans {
		n := pl.Concurrency
		if v := set.Plans[pl.ID]; v > 0 {
			n = v
		}
		c.Plans[pl.ID] = n
	}
	return c
}

// strikeReset：距离上一次瞬时限流超过这么久，连续次数从头算。
const strikeReset = 10 * time.Minute

// Account 是注册表里的账号快照：库里的账号加上解析好的模型目录和额度窗口。
// 快照只读，账号变更时整体替换，持有旧快照的请求不受影响。
type Account struct {
	*store.Account
	catalog []upstream.Model // 按适配给的顺序
	models  map[string]upstream.Model
	// known 是有模型目录；没有目录的账号视为未知，什么模型都放行。
	known bool
	// quota 是额度窗口，还没查过时为 nil。
	quota []upstream.QuotaWindow
	// credits 是付费点数（见 upstream.Credits），还没查到或上游没报时为 nil。
	credits *upstream.Credits
}

// NewAccount 用库里的账号构造号池账号（解析模型目录和额度窗口）。号池只放启用的账号；检测停用的账号时直接用它构造。
func NewAccount(a *store.Account) *Account {
	catalog := upstream.UnmarshalModels(a.ModelsJSON)
	models := make(map[string]upstream.Model, len(catalog))
	for _, m := range catalog {
		models[m.ID] = m
	}
	return &Account{Account: a, catalog: catalog, models: models, known: len(models) > 0,
		quota: upstream.UnmarshalQuota(a.QuotaJSON), credits: upstream.UnmarshalCredits(a.CreditsJSON)}
}

// attachNatives 给目录里的模型接上原样对象（按 NativeID），库里没有的留空。只在账号放进快照之前调用。
func (a *Account) attachNatives(natives map[string]json.RawMessage) {
	for i := range a.catalog {
		m := &a.catalog[i]
		if raw, ok := natives[m.NativeID]; ok && m.NativeID != "" {
			m.Native = raw
			a.models[m.ID] = *m
		}
	}
}

// Upstream 返回适配看到的账号（身份和凭据）。
func (a *Account) Upstream() upstream.Account {
	return UpstreamAccount(a.Account)
}

// UpstreamAccount 返回库里账号在适配那边的样子（身份、凭据、上游私有设置）。
func UpstreamAccount(a *store.Account) upstream.Account {
	return upstream.Account{ID: a.ID, Identity: a.Identity, Credential: a.Credential, Settings: a.UpstreamSettings}
}

// Model 返回账号目录里某模型的信息。
func (a *Account) Model(id string) (upstream.Model, bool) {
	m, ok := a.models[id]
	return m, ok
}

// Catalog 返回账号的模型目录（适配给的顺序，第一个是检测默认用的），没有目录时为空。
func (a *Account) Catalog() []upstream.Model { return a.catalog }

// resolve 在账号目录里找请求的模型。目录为空时视为未知，原样放行，由上游兜底。
func (a *Account) resolve(requested string) (string, bool) {
	if !a.known {
		return requested, true
	}
	_, ok := a.models[requested]
	return requested, ok
}

// Need 是选号的要求。Model 是请求的模型。Accept 为 nil 时按账号的模型目录找 Model（目录为空的账号放行）；不为 nil 时
// 不看目录（这类模型不在目录里，如图片模型），由 Accept 决定账号能不能接，模型原样用 Model。
type Need struct {
	Model  string
	Accept func(*Account) bool
}

// resolve 返回账号接这个要求时用的模型，接不了时 ok 为 false。
func (n Need) resolve(a *Account) (string, bool) {
	if n.Accept != nil {
		return n.Model, n.Accept(a)
	}
	return a.resolve(n.Model)
}

// Quota 返回账号的额度窗口，还没查过时为 nil。
func (a *Account) Quota() []upstream.QuotaWindow { return a.quota }

// Credits 返回账号的付费点数，还没查到或上游没报时为 nil。
func (a *Account) Credits() *upstream.Credits { return a.credits }

// OnCredits 报告账号套餐额度用完后能扣点数接着用：开了点数续用，上游报点数能用。
func (a *Account) OnCredits() bool {
	return a.UseCredits && a.credits != nil && a.credits.Usable
}

// PlanExhausted 返回账号用完了的套餐额度窗口（见 upstream.PlanExhausted），没有时 ok 为 false。
func (a *Account) PlanExhausted(now time.Time) (upstream.QuotaWindow, bool) {
	return upstream.PlanExhausted(a.quota, now)
}

// QuotaLeft 返回这个模型的剩余额度比例（适用窗口里最紧的，见 upstream.QuotaFor），不知道时 ok 为 false。
// model 为空时看全部窗口。
func (a *Account) QuotaLeft(model string) (float64, bool) {
	rem, _, ok := upstream.QuotaFor(a.quota, model)
	return rem, ok
}

// QuotaReset 返回这个模型的额度下次重置的时间（见 upstream.QuotaFor），不知道时为零值。
func (a *Account) QuotaReset(model string) time.Time {
	_, reset, _ := upstream.QuotaFor(a.quota, model)
	return reset
}

// QuotaCap 返回这个模型适用的窗口里到了调度上限的（见 upstream.QuotaWindow.Capped，上限在账号的 QuotaSettings 里），
// 有几个时取重置最晚的（要等它们都恢复）；没有时 ok 为 false。model 为空时看全部窗口。
func (a *Account) QuotaCap(model string, now time.Time) (w upstream.QuotaWindow, ok bool) {
	for _, x := range a.quota {
		if model != "" && !x.Applies(model) {
			continue
		}
		if x.Capped(a.QuotaSettings[x.Name].Limit, now) && (!ok || x.Reset.After(w.Reset)) {
			w, ok = x, true
		}
	}
	return w, ok
}

// QuotaPeers 返回和这个模型共用额度的模型（含它自己，它在最前）：额度用完时它们一起冷却。适用的窗口里有不限模型的，
// 或者不知道额度时，额度按整个账号算，是目录里的全部模型。
func (a *Account) QuotaPeers(model string) []string {
	peers := []string{model}
	add := func(id string) {
		if !slices.Contains(peers, id) {
			peers = append(peers, id)
		}
	}
	whole := true
	for _, w := range a.quota {
		if !w.Applies(model) {
			continue
		}
		if len(w.Models) == 0 {
			whole = true
			break
		}
		whole = false
		for _, id := range w.Models {
			add(id)
		}
	}
	if whole {
		for _, id := range a.ModelIDs() {
			add(id)
		}
	}
	return peers
}

// ModelIDs 返回账号目录里的模型 ID，按 ID 排序。
func (a *Account) ModelIDs() []string {
	ids := make([]string, 0, len(a.models))
	for id := range a.models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

type cooldownKey struct {
	accountID int64
	model     string
}

type cooldown struct {
	until  time.Time
	reason string
	// set 是写入（或延长）的时间，从库读回的按读回时间算。只有在它之后刷新的额度才能用来提前解除。
	set time.Time
}

type strike struct {
	count int
	last  time.Time
}

// CooldownInfo 是一条生效中的冷却，供管理端展示。
type CooldownInfo struct {
	Model  string    `json:"model"`
	Until  time.Time `json:"-"`
	Reason string    `json:"reason"`
}

// Lease 是一次选号的结果：占用了账号的一个并发名额，用完必须调用 Release（可重复调用）。
type Lease struct {
	Account *Account
	Model   string // 在该账号目录里解析出的模型 ID
	// InUse、Limit 是选中时该账号的并发占用（含本次）和生效中的上限（新号预热中是压低后的上限）。
	InUse int
	Limit int
	// Affinity 是会话粘性的结果：没有优先账号时为空；选中优先账号为 AffinityHit；否则是没选它的原因
	// （AffinityUnavailable 等）。
	Affinity string

	pool *Pool
	once sync.Once
}

// Release 归还并发名额。
func (l *Lease) Release() {
	if l.pool == nil {
		return // DetachedLease 不占名额
	}
	l.once.Do(func() { l.pool.release(l.Account.ID) })
}

// DetachedLease 返回不经过选号、不占并发名额的租约（账号检测用，停用的账号也能用），Release 什么也不做。
// InUse、Limit 为 0。
func DetachedLease(a *Account, model string) *Lease {
	return &Lease{Account: a, Model: model}
}

// Pool 持有启用账号的快照，按模型可用性、冷却和并发选号。
type Pool struct {
	store *store.Store
	enc   store.Encryptor

	// reloadMu 串行化 Reload，保证后发起的重新加载不会被先发起的旧快照覆盖。
	reloadMu sync.Mutex
	accounts atomic.Pointer[[]*Account] // 按 ID 升序
	// natives 是目录里模型的原样对象（键是内容标识，见 upstream.Model.Native），只留快照里用到的；Reload 时只从库取
	// 新出现的。同样的对象各账号共用一份。持有 reloadMu 时读写。
	natives map[string]json.RawMessage

	cursor       atomic.Uint64
	defaultLimit atomic.Pointer[Concurrency]
	// lowQuota 是避让阈值（math.Float64bits 存的比例）：剩余额度低于它的账号先不选，0 表示不避让。
	lowQuota atomic.Uint64
	// requireProxy 为 true 时没绑定代理的账号不参与调度。
	requireProxy atomic.Bool

	mu        sync.Mutex
	cooldowns map[cooldownKey]cooldown
	inflight  map[int64]int
	freed     chan struct{} // 有名额释放时关闭并换新，唤醒等待者
	strikes   map[int64]strike
	// paused 是整个账号暂停调度到什么时候（代理连不上时），只在内存里，不落库。
	paused map[int64]time.Time
	// health 是各账号近期的失败率和首字延迟，智能选号用，只在内存里。
	health map[int64]*health
	// strategy 是选号方式（Strategy*），空串按轮询；resetFirst 是重置优先的设置（ResetFirst），没设时按长周期、不分流。
	strategy   atomic.Value
	resetFirst atomic.Value
	// warmup 是新号预热与请求节奏的设置（*WarmupConfig），nil 或未启用时整套不生效。
	warmup atomic.Value
	// success 是各账号累计成功数（预热进度用），nextFree 是各账号下一次可发起请求的最早时间（节奏用）。
	// 都只在内存里，重启清零；预热进度另算号龄一份取较大者，所以清零不会把老账号重新限流。
	success  map[int64]int
	nextFree map[int64]time.Time
}

// New 构造一个空号池，使用前需调用 Reload（和 LoadCooldowns）。
func New(st *store.Store, enc store.Encryptor) *Pool {
	p := &Pool{
		store:     st,
		enc:       enc,
		cooldowns: map[cooldownKey]cooldown{},
		inflight:  map[int64]int{},
		freed:     make(chan struct{}),
		strikes:   map[int64]strike{},
		paused:    map[int64]time.Time{},
		health:    map[int64]*health{},
		success:   map[int64]int{},
		nextFree:  map[int64]time.Time{},
	}
	p.defaultLimit.Store(&Concurrency{Other: DefaultOtherConcurrency})
	return p
}

// Reload 从库重新加载启用账号，整体替换快照。启动时和账号变更（导入、同步、启停、删除、
// 额度刷新、修改并发上限）落库后调用。
func (p *Pool) Reload(ctx context.Context) error {
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	rows, err := p.store.ListEnabledAccounts(ctx, p.enc)
	if err != nil {
		return err
	}
	accounts := make([]*Account, 0, len(rows))
	for _, a := range rows {
		accounts = append(accounts, NewAccount(a))
	}
	natives, err := p.loadNatives(ctx, accounts)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		a.attachNatives(natives)
	}
	p.natives = natives
	p.accounts.Store(&accounts)
	return nil
}

// loadNatives 返回账号目录里用到的原样对象：上次加载过的沿用，新出现的从库取。调用方持有 reloadMu。
func (p *Pool) loadNatives(ctx context.Context, accounts []*Account) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	var missing []string
	for _, a := range accounts {
		for _, m := range a.catalog {
			if m.NativeID == "" {
				continue
			}
			if _, ok := out[m.NativeID]; ok {
				continue
			}
			if raw, ok := p.natives[m.NativeID]; ok {
				out[m.NativeID] = raw
			} else if !slices.Contains(missing, m.NativeID) {
				missing = append(missing, m.NativeID)
			}
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	got, err := p.store.ModelNatives(ctx, missing)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, got)
	return out, nil
}

// SetQuota 换上账号的额度窗口（生成请求的响应头里带来的），只改内存快照：复制一份账号换掉额度，其余不变；
// 账号不在号池里时什么都不做。落库由调用方负责。
func (p *Pool) SetQuota(accountID int64, windows []upstream.QuotaWindow) {
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	cur := p.snapshot()
	for i, a := range cur {
		if a.ID != accountID {
			continue
		}
		next := slices.Clone(cur)
		na := *a
		na.quota = windows
		next[i] = &na
		p.accounts.Store(&next)
		return
	}
}

// SetCredits 换上账号的付费点数（生成请求的响应头里带来的），只改内存快照，同 SetQuota。
func (p *Pool) SetCredits(accountID int64, c *upstream.Credits) {
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	cur := p.snapshot()
	for i, a := range cur {
		if a.ID != accountID {
			continue
		}
		next := slices.Clone(cur)
		na := *a
		na.credits = c
		next[i] = &na
		p.accounts.Store(&next)
		return
	}
}

// LoadCooldowns 从库读回未过期的冷却（顺手清理过期的），合并进内存。启动时调用一次；
// 运行中内存是准的，库只是持久化副本。
func (p *Pool) LoadCooldowns(ctx context.Context) error {
	rows, err := p.store.ActiveCooldowns(ctx, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range rows {
		p.setCooldownLocked(cooldownKey{c.AccountID, c.Model}, time.UnixMilli(c.Until), c.Reason)
	}
	return nil
}

// Scope 是选号范围：只用分组（store.Account.GroupID）在其中的账号，来自 API Key 限定的分组；为空表示不限，
// 全部账号都能用。未分组的账号只在不限时能用。
type Scope []int64

// Allows 报告账号在不在范围里。
func (s Scope) Allows(a *store.Account) bool {
	return len(s) == 0 || slices.Contains(s, a.GroupID)
}

// candidate 是选号时一个能用的账号和它解析出的模型。
type candidate struct {
	account *Account
	model   string
	// credits 是套餐额度用完了、要扣点数接着用（开了点数续用），排在别的账号后面。
	credits bool
}

// SetDefaultConcurrency 设置账号没有单独设置时按套餐的并发上限，立即生效。其他套餐的上限不是正数时不改。
func (p *Pool) SetDefaultConcurrency(c Concurrency) {
	if c.Other > 0 {
		p.defaultLimit.Store(&c)
	}
}

// SetLowQuota 设置避让阈值（0～1 的比例）：某账号这个模型的剩余额度低于它时先不选；能选的都低于它时不避让。
func (p *Pool) SetLowQuota(threshold float64) {
	p.lowQuota.Store(math.Float64bits(threshold))
}

// Limit 返回账号的并发上限：单独设置的优先，否则按账号的套餐取默认值。
func (p *Pool) Limit(a *Account) int {
	if a.MaxConcurrency > 0 {
		return a.MaxConcurrency
	}
	return p.defaultLimit.Load().For(a.Tier)
}

// Accounts 返回当前快照里的启用账号，按 ID 升序，只读。
func (p *Pool) Accounts() []*Account {
	return p.snapshot()
}

func (p *Pool) snapshot() []*Account {
	if s := p.accounts.Load(); s != nil {
		return *s
	}
	return nil
}

// 会话粘性的结果（Lease.Affinity）：选中了优先账号，或没选它的原因。
const (
	AffinityHit         = "hit"         // 选中了优先账号
	AffinityUnavailable = "unavailable" // 不在号池里（停用、删除、代理停用）或目录里没有这个模型
	AffinityFailed      = "failed"      // 这次请求已经在它上面失败过
	AffinityPaused      = "paused"      // 代理连不上，暂停调度中
	AffinityCooldown    = "cooldown"    // 这个模型在冷却
	AffinityBusy        = "busy"        // 并发已满（不等它，直接换号）
	AffinityLowQuota    = "low_quota"   // 剩余额度低于避让阈值，而别的账号充足
	AffinityQuotaCap    = "quota_cap"   // 额度窗口用到了调度上限，到重置为止不派新请求
	// AffinityQuotaOut 是套餐额度用完了：没开点数续用（或点数不能用）时到重置为止不派新请求，开了时先用别的账号。
	AffinityQuotaOut = "quota_exhausted"
)

// Select 为请求的模型在 scope 里选一个可用账号，占用它的一个并发名额；不等待。
// exclude 是本次请求已经试过的账号，不再选；prefer 是优先的账号（会话粘性，0 表示没有）。
func (p *Pool) Select(scope Scope, requested string, exclude map[int64]bool, prefer int64) (*Lease, error) {
	lease, _, err := p.pick(scope, Need{Model: requested}, exclude, prefer, false)
	return lease, err
}

// minRetryWake 是按最早可用时刻唤醒时的最短等待：时刻刚好到了也等这么一下，不会原地打转。
const minRetryWake = 10 * time.Millisecond

// Acquire 同 Select，但支持该模型的账号有因为并发已满或预热节奏未到而不可用的，就等名额释放或节奏放行，最多 wait。
// waitPrefer 为 true 时（严格粘性）优先账号只是并发已满或节奏未到，就先等它，不借别的账号；等到 wait 用完还没空位，
// 再按 Select 借别的账号。等不到时返回最后一次的 *UnavailableError；ctx 取消时返回 ctx.Err()。
func (p *Pool) Acquire(ctx context.Context, scope Scope, requested string, exclude map[int64]bool, prefer int64, waitPrefer bool, wait time.Duration) (*Lease, error) {
	return p.AcquireFor(ctx, scope, Need{Model: requested}, exclude, prefer, waitPrefer, wait)
}

// AcquireFor 同 Acquire，按选号要求 need 找能接的账号（见 Need）。
func (p *Pool) AcquireFor(ctx context.Context, scope Scope, need Need, exclude map[int64]bool, prefer int64, waitPrefer bool, wait time.Duration) (*Lease, error) {
	deadline := time.Now().Add(wait)
	for {
		lease, freed, err := p.pick(scope, need, exclude, prefer, waitPrefer)
		var ue *UnavailableError
		if err == nil || !errors.As(err, &ue) || !ue.Busy {
			return lease, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if ue.preferBusy {
				waitPrefer = false // 等不到优先账号的名额：临时借别的账号
				continue
			}
			return nil, err
		}
		// 有名额释放、到了最早可用的时刻（节奏放行、冷却结束）或等到时限都再选一次：节奏挡住的账号到点就能用，
		// 不会有名额释放来唤醒，只等释放会白等到时限。到时限后的这一次不再等（见上），严格粘性在这时改为借别的账号。
		d := remaining
		if !ue.RetryAt.IsZero() {
			if until := time.Until(ue.RetryAt); until < d {
				d = max(until, minRetryWake)
			}
		}
		timer := time.NewTimer(d)
		select {
		case <-freed:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// pick 选号并占用名额。prefer 不为 0 时它能接就选它（会话粘性），不能接时按轮询选别的，Lease.Affinity 记下原因；
// waitPrefer 为 true 且它只是并发已满（额度也不低）时不选别的，返回 preferBusy 的 *UnavailableError 让调用方等它。
// 返回的 freed 是选号时刻的释放通道，并发已满时可等它，不会漏掉中间的释放。
// scope 外的账号当作不在号池里：范围里一个可调度的账号都没有时返回 ErrNoAccount；有可调度的账号、但都接不了
// need 时返回 ErrModelNotFound。
func (p *Pool) pick(scope Scope, need Need, exclude map[int64]bool, prefer int64, waitPrefer bool) (*Lease, <-chan struct{}, error) {
	// 解析模型不需要锁。
	accounts := p.snapshot()
	supported := make([]candidate, 0, len(accounts))
	schedulable := 0
	requireProxy := p.requireProxy.Load()
	for _, a := range accounts {
		if !scope.Allows(a.Account) {
			continue // 不在 Key 限定的分组里
		}
		if requireProxy && a.ProxyURL == "" {
			continue // 设置了只用绑定代理的账号
		}
		if a.ProxyDisabled {
			continue // 绑定的代理停用了，不改成直连
		}
		schedulable++
		if model, ok := need.resolve(a); ok {
			supported = append(supported, candidate{account: a, model: model})
		}
	}
	if len(supported) == 0 {
		if schedulable > 0 {
			return nil, nil, ErrModelNotFound
		}
		return nil, nil, ErrNoAccount
	}

	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var retryAt time.Time
	busy := false
	var preferBusy *candidate // 优先账号只是并发已满时是它
	// affinity 是优先账号的结果，先假定它不在号池里或不支持这个模型，下面逐项判断。
	affinity := ""
	if prefer != 0 {
		affinity = AffinityUnavailable
	}
	note := func(id int64, reason string) {
		if id == prefer {
			affinity = reason
		}
	}
	candidates := supported[:0:0]
	for _, c := range supported {
		if exclude[c.account.ID] {
			note(c.account.ID, AffinityFailed)
			continue
		}
		if until, ok := p.paused[c.account.ID]; ok {
			if now.Before(until) {
				if retryAt.IsZero() || until.Before(retryAt) {
					retryAt = until
				}
				note(c.account.ID, AffinityPaused)
				continue
			}
			delete(p.paused, c.account.ID)
		}
		if cd, ok := p.activeCooldownLocked(cooldownKey{c.account.ID, c.model}, now); ok {
			if retryAt.IsZero() || cd.until.Before(retryAt) {
				retryAt = cd.until
			}
			note(c.account.ID, AffinityCooldown)
			continue
		}
		// 额度窗口用到了调度上限：到重置为止不选，和冷却一样按重置时间算最早可用。
		if w, ok := c.account.QuotaCap(c.model, now); ok {
			if !w.Reset.IsZero() && (retryAt.IsZero() || w.Reset.Before(retryAt)) {
				retryAt = w.Reset
			}
			note(c.account.ID, AffinityQuotaCap)
			continue
		}
		// 套餐额度用完了（生图另有额度，不看它）：开了点数续用、点数能用时照常选，排在别的账号后面；否则到重置为止
		// 不选，上游会扣点数或拒绝。
		if need.Accept == nil {
			if w, ok := c.account.PlanExhausted(now); ok {
				if !c.account.OnCredits() {
					if !w.Reset.IsZero() && (retryAt.IsZero() || w.Reset.Before(retryAt)) {
						retryAt = w.Reset
					}
					note(c.account.ID, AffinityQuotaOut)
					continue
				}
				c.credits = true
			}
		}
		limit := p.Limit(c.account)
		if wc := p.warmupCfg(); wc != nil {
			// 请求节奏：距上次发起不足最小间隔，暂不可用，等到 nextFree。
			if nf, ok := p.nextFree[c.account.ID]; ok && now.Before(nf) {
				if retryAt.IsZero() || nf.Before(retryAt) {
					retryAt = nf
				}
				busy = true
				note(c.account.ID, AffinityBusy)
				// 严格粘性下和并发已满一样先等它：间隔最多几秒，等一下就能保住缓存命中，不必借号。
				if c.account.ID == prefer {
					preferBusy = &c
				}
				continue
			}
			// 新号预热：按进度压低并发上限。
			limit = warmLimit(wc, limit, p.warmProgressLocked(wc, c.account, now))
		}
		if p.inflight[c.account.ID] >= limit {
			busy = true
			note(c.account.ID, AffinityBusy)
			if c.account.ID == prefer {
				preferBusy = &c
			}
			continue
		}
		candidates = append(candidates, c)
	}
	threshold := math.Float64frombits(p.lowQuota.Load())
	// 严格粘性：优先账号只是并发已满就等它，额度低于避让阈值、要扣点数的不等（空出来也会先避开它）。
	if waitPrefer && preferBusy != nil && !preferBusy.credits {
		if rem, ok := preferBusy.account.QuotaLeft(preferBusy.model); threshold <= 0 || !ok || rem >= threshold {
			return nil, p.freed, &UnavailableError{RetryAt: retryAt, Busy: true, preferBusy: true}
		}
	}
	if len(candidates) == 0 {
		return nil, p.freed, &UnavailableError{RetryAt: retryAt, Busy: busy}
	}
	// 额度避让：先排除这个模型剩余额度低于阈值的账号；都低时不避让。没有额度信息的视为正常。
	if threshold > 0 {
		healthy := candidates[:0:0]
		for _, c := range candidates {
			if rem, ok := c.account.QuotaLeft(c.model); !ok || rem >= threshold {
				healthy = append(healthy, c)
			} else {
				note(c.account.ID, AffinityLowQuota)
			}
		}
		if len(healthy) > 0 {
			candidates = healthy
		}
	}
	// 要扣点数的排在最后：别的账号还有套餐额度时先用它们。
	plain := candidates[:0:0]
	for _, c := range candidates {
		if !c.credits {
			plain = append(plain, c)
		} else {
			note(c.account.ID, AffinityQuotaOut)
		}
	}
	if len(plain) > 0 {
		candidates = plain
	}
	// 会话粘性：优先账号能接就用它；否则按选号方式选（见 strategy.go）。
	var c candidate
	found := false
	for _, x := range candidates {
		if x.account.ID == prefer {
			c, found, affinity = x, true, AffinityHit
			break
		}
	}
	if !found {
		c = p.chooseLocked(candidates, now)
	}
	p.inflight[c.account.ID]++
	limit := p.Limit(c.account)
	if wc := p.warmupCfg(); wc != nil {
		prog := p.warmProgressLocked(wc, c.account, now)
		limit = warmLimit(wc, limit, prog)
		// 请求节奏：按进度算下一次可发起的最早时间，隔开同一账号连续的请求。
		if iv := warmInterval(wc, prog); iv > 0 {
			p.nextFree[c.account.ID] = now.Add(iv)
		}
	}
	return &Lease{Account: c.account, Model: c.model, InUse: p.inflight[c.account.ID], Limit: limit,
		Affinity: affinity, pool: p}, nil, nil
}

// HoldWindow 是会话粘性临时借号时保留原绑定的上限：原账号在这段时间内能恢复，就只是临时借号、不改绑。
const HoldWindow = 5 * time.Minute

// Recoverable 报告账号能否在 within 内重新接这个模型的请求：还在号池里、能调度、目录里有这个模型，冷却、代理暂停和
// 额度调度上限在 within 内结束，额度不低于避让阈值。并发已满不影响（名额很快会释放）。会话粘性换号后据此
// 决定临时借号（保留原绑定）还是改绑。不在 scope 里的账号（改了分组）不能再用，返回 false。
func (p *Pool) Recoverable(scope Scope, accountID int64, requested string, within time.Duration) bool {
	return p.RecoverableFor(scope, accountID, Need{Model: requested}, within)
}

// RecoverableFor 同 Recoverable，按选号要求 need 判断（见 Need）。
func (p *Pool) RecoverableFor(scope Scope, accountID int64, need Need, within time.Duration) bool {
	var a *Account
	for _, x := range p.snapshot() {
		if x.ID == accountID {
			a = x
			break
		}
	}
	if a == nil || !scope.Allows(a.Account) || a.ProxyDisabled || (p.requireProxy.Load() && a.ProxyURL == "") {
		return false
	}
	model, ok := need.resolve(a)
	if !ok {
		return false
	}
	now := time.Now()
	limit := now.Add(within)
	p.mu.Lock()
	defer p.mu.Unlock()
	if until, ok := p.paused[accountID]; ok && until.After(limit) {
		return false
	}
	if cd, ok := p.activeCooldownLocked(cooldownKey{accountID, model}, now); ok && cd.until.After(limit) {
		return false
	}
	if w, ok := a.QuotaCap(model, now); ok && (w.Reset.IsZero() || w.Reset.After(limit)) {
		return false
	}
	// 套餐额度用完了：要扣点数的不算恢复（先用别的账号），没开点数续用的到重置为止不能用。
	if w, ok := a.PlanExhausted(now); ok && need.Accept == nil && (a.OnCredits() || w.Reset.IsZero() || w.Reset.After(limit)) {
		return false
	}
	if threshold := math.Float64frombits(p.lowQuota.Load()); threshold > 0 {
		if rem, ok := a.QuotaLeft(model); ok && rem < threshold {
			return false
		}
	}
	return true
}

func (p *Pool) release(accountID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inflight[accountID]--; p.inflight[accountID] <= 0 {
		delete(p.inflight, accountID)
	}
	close(p.freed)
	p.freed = make(chan struct{})
}

// InFlight 返回账号当前占用的并发名额数。
func (p *Pool) InFlight(accountID int64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inflight[accountID]
}

// InFlightAll 返回所有账号当前占用的并发名额数（账号 ID → 占用数，占用为 0 的不在表里），一次加锁取快照。
func (p *Pool) InFlightAll() map[int64]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.inflight)
}

// Lookup 在 scope 里启用账号的目录里找请求的模型，返回第一个找到的模型信息。
func (p *Pool) Lookup(scope Scope, requested string) (upstream.Model, bool) {
	for _, a := range p.snapshot() {
		if !a.known || !scope.Allows(a.Account) {
			continue
		}
		if m, ok := a.models[requested]; ok {
			return m, true
		}
	}
	return upstream.Model{}, false
}

// Models 返回 scope 里启用账号模型目录的并集，按 ID 排序。同一个模型取第一个账号的条目。
func (p *Pool) Models(scope Scope) []upstream.Model {
	seen := map[string]upstream.Model{}
	for _, a := range p.snapshot() {
		if !scope.Allows(a.Account) {
			continue
		}
		for id, m := range a.models {
			if _, ok := seen[id]; !ok {
				seen[id] = m
			}
		}
	}
	out := make([]upstream.Model, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Any 报告 scope 里有没有满足 accept 的启用账号。
func (p *Pool) Any(scope Scope, accept func(*Account) bool) bool {
	for _, a := range p.snapshot() {
		if scope.Allows(a.Account) && accept(a) {
			return true
		}
	}
	return false
}

// NativeModels 返回 scope 里启用账号目录中有原样对象（upstream.Model.Native）的模型：账号按 ID、各账号按目录的顺序，
// 同一个模型取第一个有原样对象的账号的条目。
func (p *Pool) NativeModels(scope Scope) []upstream.Model {
	var out []upstream.Model
	seen := map[string]bool{}
	for _, a := range p.snapshot() {
		if !scope.Allows(a.Account) {
			continue
		}
		for _, m := range a.catalog {
			if len(m.Native) == 0 || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out
}

// activeCooldownLocked 返回生效中的冷却，过期的顺手删掉。调用方持有 p.mu。
func (p *Pool) activeCooldownLocked(key cooldownKey, now time.Time) (cooldown, bool) {
	cd, ok := p.cooldowns[key]
	if !ok {
		return cooldown{}, false
	}
	if now.Before(cd.until) {
		return cd, true
	}
	delete(p.cooldowns, key)
	return cooldown{}, false
}

// setCooldownLocked 写入内存冷却，只延长不缩短。返回是否有变化。调用方持有 p.mu。
func (p *Pool) setCooldownLocked(key cooldownKey, until time.Time, reason string) bool {
	if existing, ok := p.cooldowns[key]; ok && !until.After(existing.until) {
		return false
	}
	p.cooldowns[key] = cooldown{until: until, reason: reason, set: time.Now()}
	return true
}

// Cooldown 让账号的若干模型冷却到 until，reason 是分类（如 rate_limit）。不会缩短已有的更晚截止时间。
// 内存立即生效，有变化的在一个事务里写库（不随请求取消）：额度耗尽时同窗口的模型一起冷却，换号前只等一次写库。
// 写库失败只记日志，重启后这些冷却会丢。
func (p *Pool) Cooldown(ctx context.Context, accountID int64, until time.Time, reason string, models ...string) {
	if !until.After(time.Now()) {
		return
	}
	var changed []store.Cooldown
	p.mu.Lock()
	for _, m := range models {
		if p.setCooldownLocked(cooldownKey{accountID, m}, until, reason) {
			changed = append(changed, store.Cooldown{AccountID: accountID, Model: m, Until: until.UnixMilli(), Reason: reason})
		}
	}
	p.mu.Unlock()
	if len(changed) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := p.store.SetCooldowns(ctx, changed...); err != nil {
		slog.ErrorContext(ctx, "冷却写库失败", "account_id", accountID, "models", models, "err", err)
	}
}

// RelaxCooldown 把账号这个模型的冷却从 from 缩短到 to、原因改成 reason：只在冷却还是 from 那一次设的时才改
// （期间别的请求设了更晚的就不动），内存和库都改。事后发现冷却设重了时用（见 relay 的请求被拒）。返回是否改了。
func (p *Pool) RelaxCooldown(ctx context.Context, accountID int64, model string, from, to time.Time, reason string) bool {
	if !to.Before(from) {
		return false
	}
	key := cooldownKey{accountID, model}
	p.mu.Lock()
	cur, ok := p.cooldowns[key]
	if !ok || !cur.until.Equal(from) {
		p.mu.Unlock()
		return false
	}
	p.cooldowns[key] = cooldown{until: to, reason: reason, set: cur.set}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	c := store.Cooldown{AccountID: accountID, Model: model, Until: to.UnixMilli(), Reason: reason}
	if err := p.store.RelaxCooldown(ctx, c, from.UnixMilli()); err != nil {
		slog.ErrorContext(ctx, "缩短冷却写库失败", "account_id", accountID, "model", model, "err", err)
	}
	return true
}

// ReconcileCooldowns 按当前快照里的额度，提前解除已经恢复的"额度耗尽"冷却：冷却写入后查过额度，
// 该账号这个模型的额度还有剩余，或开了点数续用、查到点数能用（套餐额度用完后扣点数接着用；只看目录里的模型，目录还没
// 查到时同选号一样放行；生图另有额度，不因点数解除）。内存和库都删。返回解除的条数。刷新额度后调用。
func (p *Pool) ReconcileCooldowns(ctx context.Context) int {
	accounts := map[int64]*Account{}
	for _, a := range p.snapshot() {
		accounts[a.ID] = a
	}
	var cleared []store.Cooldown
	p.mu.Lock()
	for key, cd := range p.cooldowns {
		if cd.reason != string(upstream.KindQuotaExhausted) {
			continue
		}
		a := accounts[key.accountID]
		if a == nil {
			continue
		}
		if !time.UnixMilli(a.QuotaRefreshedAt).After(cd.set) {
			continue // 额度是冷却之前查的，不能说明已恢复
		}
		_, listed := a.models[key.model]
		listed = listed || !a.known
		if rem, ok := a.QuotaLeft(key.model); (ok && rem > 0) || (listed && a.OnCredits()) {
			delete(p.cooldowns, key)
			cleared = append(cleared, store.Cooldown{AccountID: key.accountID, Model: key.model})
		}
	}
	p.mu.Unlock()
	if len(cleared) == 0 {
		return 0
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, c := range cleared {
		slog.InfoContext(ctx, "额度已恢复，提前解除冷却", "account_id", c.AccountID, "model", c.Model)
	}
	if err := p.store.DeleteCooldowns(ctx, cleared...); err != nil {
		slog.ErrorContext(ctx, "删除冷却失败", "count", len(cleared), "err", err)
	}
	return len(cleared)
}

// Cooldowns 返回生效中的冷却，按账号分组，每组按模型排序。
func (p *Pool) Cooldowns() map[int64][]CooldownInfo {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[int64][]CooldownInfo{}
	for key := range p.cooldowns {
		if cd, ok := p.activeCooldownLocked(key, now); ok {
			out[key.accountID] = append(out[key.accountID], CooldownInfo{Model: key.model, Until: cd.until, Reason: cd.reason})
		}
	}
	for _, list := range out {
		sort.Slice(list, func(i, j int) bool { return list[i].Model < list[j].Model })
	}
	return out
}

// NoteRateLimit 记一次没带恢复时间的瞬时限流，返回该账号连续第几次。
// 距上一次超过 strikeReset，或中间成功过（NoteSuccess），从 1 重新算。
func (p *Pool) NoteRateLimit(accountID int64) int {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.strikes[accountID]
	if now.Sub(s.last) > strikeReset {
		s.count = 0
	}
	s.count++
	s.last = now
	p.strikes[accountID] = s
	return s.count
}

// ForgiveRateLimit 撤销一次 NoteRateLimit：事后发现那次 429 不是账号的问题（见 relay 的请求被拒），不让它把
// 之后的冷却翻倍。
func (p *Pool) ForgiveRateLimit(accountID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.strikes[accountID]; ok && s.count > 0 {
		s.count--
		p.strikes[accountID] = s
	}
}

// SetRequireProxy 设置是否只用绑定了代理的账号。
func (p *Pool) SetRequireProxy(on bool) {
	p.requireProxy.Store(on)
}

// Pause 让整个账号暂停调度到 until（代理连不上时），只在内存里；不缩短已有的更晚截止时间。
func (p *Pool) Pause(accountID int64, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.paused[accountID]; !ok || until.After(cur) {
		p.paused[accountID] = until
	}
}

// Paused 返回暂停调度中的账号和截止时间。
func (p *Pool) Paused() map[int64]time.Time {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[int64]time.Time{}
	for id, until := range p.paused {
		if now.Before(until) {
			out[id] = until
		}
	}
	return out
}

// NoteSuccess 记一次成功：清零账号的瞬时限流连续次数，计入近期失败率（见 strategy.go）。firstByte 是流式请求
// 从发出到收到第一帧的时间，计入首字延迟；非流式和账号检测传 0（整段生成完才返回，不可比）。
func (p *Pool) NoteSuccess(accountID int64, firstByte time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.strikes, accountID)
	p.healthLocked(accountID).note(false, firstByte, time.Now())
	// 预热进度：累计成功数到达阈值即可，不再往上加（控制取值范围）。
	if wc := p.warmupCfg(); wc != nil && wc.Successes > 0 && p.success[accountID] < wc.Successes {
		p.success[accountID]++
	}
}

// Label 返回账号在日志、用量详情、告警里的称呼：邮箱，没有时用名称，再没有用凭据的称呼（打过码），都没有时用账号 ID。
func (a *Account) Label() string {
	return Label(a.Account)
}

// Label 返回库里账号的称呼，见 Account.Label。
func Label(a *store.Account) string {
	switch {
	case a.Email != "":
		return a.Email
	case a.Name != "":
		return a.Name
	case a.CredentialHint != "":
		return a.CredentialHint
	}
	return fmt.Sprintf("#%d", a.ID)
}
