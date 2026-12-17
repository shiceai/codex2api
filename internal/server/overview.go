package server

import (
	"net/http"
	"slices"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 概览页的数据（GET /api/admin/overview?since=浏览器本地今天零点）：今日和昨日同一时段的合计、全部用量的总计、
// 每小时的用量和耗时、每 15 分钟的请求健康、按模型和按账号的今日用量、号池状态。用量都从用量表算，号池状态读内存。

// healthBucket 是请求健康每一格的时长，一天 96 格。
const healthBucket = 15 * time.Minute

type overviewView struct {
	// Today 是从 since 起到现在的合计；Yesterday 是昨天同一时段（since 往前 24 小时到现在往前 24 小时），算"较昨日"。
	Today     store.UsageSummary `json:"today"`
	Yesterday store.UsageSummary `json:"yesterday"`
	// Totals 是全部用量的总计（含已按保留期清理掉的），Since 是统计起点。
	Totals store.UsageTotals `json:"totals"`
	// FirstTokenAvg 是今日成功请求的平均首字（毫秒，见 store.UsageRecord.FirstTokenMs），RateAvg 是平均速率（Token/秒，
	// 口径见 store.RateMinTokens），没有样本时没有。
	FirstTokenAvg *int64                  `json:"first_token_avg,omitempty"`
	RateAvg       *float64                `json:"rate_avg,omitempty"`
	Hourly        []*store.HourlyUsage    `json:"hourly"`
	Health        []healthBucketView      `json:"health"`
	UsageByModel  []*store.ModelUsageStat `json:"usage_by_model"`
	ByAccount     []accountUsageView      `json:"by_account"`
	Pool          poolView                `json:"pool"`
}

// healthBucketView 是请求健康的一格：各类结果的请求数。可用率 = 成功 /（成功 + 上游 + 本地），调用方造成的不算。
type healthBucketView struct {
	Start    int64 `json:"start"`
	Success  int64 `json:"success"`
	Upstream int64 `json:"upstream"` // 上游返回的错误
	Local    int64 `json:"local"`    // 网关、网络的错误：没号可用、号池暂停、流式空闲超时、连不上上游或代理
	Caller   int64 `json:"caller"`   // 调用方自己造成的（见 relay.CallerFailure）
	// FirstTokenAvg 是这一格成功请求的平均首字（毫秒），RateAvg 是平均速率（Token/秒），没有样本时没有。
	FirstTokenAvg *int64   `json:"first_token_avg,omitempty"`
	RateAvg       *float64 `json:"rate_avg,omitempty"`
}

// accountUsageView 是一个账号今日的用量。Name 是账号名称（没有时是邮箱，再没有是打码的 Key），账号已删除时
// Name、Email 为空；Plan 是订阅名（还没查过额度为空），Tier 是套餐 ID（见 upstream.PlanLister）。
type accountUsageView struct {
	store.AccountUsageStat
	Name     string `json:"name"`
	Email    string `json:"email"`
	Plan     string `json:"plan"`
	Tier     string `json:"tier"`
	InFlight int    `json:"in_flight"`
}

// poolView 是号池里各状态的账号数（互斥，按停用、未同步、暂停、冷却、预热、可用的顺序归类）和并发占用。
type poolView struct {
	Total int `json:"total"`
	// Available 能接请求、没有模型在冷却；Cooling 有模型在冷却（其它模型照常可用）；Warming 是新号预热中（并发压低）。
	Available int `json:"available"`
	Cooling   int `json:"cooling"`
	Warming   int `json:"warming"`
	// Paused 暂停调度：代理连不上或已停用，或只用绑定代理的账号时没绑代理。
	Paused int `json:"paused"`
	// Disabled 是停用的账号，Banned、TokenInvalid 是其中被上游停用、Key 无效被自动停用的。
	Disabled     int `json:"disabled"`
	Banned       int `json:"banned"`
	TokenInvalid int `json:"token_invalid"`
	Unsynced     int `json:"unsynced"` // 保留字段，账号导入时已同步，恒为 0
	// Slots 是能接请求的账号（可用、冷却、预热）的并发上限之和（预热中的按压低后的），InFlight 是进行中的请求数。
	Slots    int `json:"slots"`
	InFlight int `json:"in_flight"`
	// LimitMin、LimitMax 是能接请求的账号里单个账号并发上限（同 Slots 的算法）的最小、最大值，没有这样的账号时为 0。
	LimitMin int `json:"limit_min"`
	LimitMax int `json:"limit_max"`
}

func (s *Service) adminOverview(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	since, err := overviewSince(r.URL.Query().Get("since"), now)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	fail := func(err error) { adminError(w, http.StatusInternalServerError, err.Error()) }
	var v overviewView
	if v.Today, err = s.store.UsageSummaryBetween(ctx, since, 0); err != nil {
		fail(err)
		return
	}
	day := (24 * time.Hour).Milliseconds()
	if v.Yesterday, err = s.store.UsageSummaryBetween(ctx, since-day, now.UnixMilli()-day); err != nil {
		fail(err)
		return
	}
	if v.Totals, err = s.store.UsageTotals(ctx); err != nil {
		fail(err)
		return
	}
	// 按模型统计和按小时趋势用同一个起点，数字对得上；趋势固定 24 个小时（今日时是当天 0～23 点，没到的小时为 0）。
	if v.UsageByModel, err = s.store.UsageByModel(ctx, since, true); err != nil {
		fail(err)
		return
	}
	rows, err := s.store.UsageHourly(ctx, since)
	if err != nil {
		fail(err)
		return
	}
	v.Hourly = fillHours(since, 24, rows)
	lat, err := s.store.UsageLatencies(ctx, since)
	if err != nil {
		fail(err)
		return
	}
	fillLatencies(v.Hourly, since, lat)
	v.FirstTokenAvg = firstTokenAvg(lat)
	v.RateAvg = rateAvg(lat)
	counts, err := s.store.UsageHealth(ctx, since, healthBucket.Milliseconds())
	if err != nil {
		fail(err)
		return
	}
	v.Health = healthBuckets(since, counts, s.relay.FailureSource)
	fillHealthLatency(v.Health, since, lat)
	accounts, err := s.store.ListAccounts(ctx, s.enc)
	if err != nil {
		fail(err)
		return
	}
	stats, err := s.store.UsageByAccount(ctx, since)
	if err != nil {
		fail(err)
		return
	}
	inflight := s.relay.InFlight()
	v.ByAccount = accountUsage(stats, accounts, inflight)
	v.Pool = s.poolStatus(accounts, inflight)
	writeJSON(w, http.StatusOK, v)
}

// fillLatencies 按成功请求的耗时算每小时的分位数，填进 hours（从 since 起每小时一项）。
func fillLatencies(hours []*store.HourlyUsage, since int64, lat []store.UsageLatency) {
	first := make([][]int64, len(hours))
	total := make([][]int64, len(hours))
	for _, l := range lat {
		i := (l.CreatedAt - since) / time.Hour.Milliseconds()
		if i < 0 || i >= int64(len(hours)) {
			continue
		}
		total[i] = append(total[i], l.LatencyMs)
		if l.FirstTokenMs != nil {
			first[i] = append(first[i], *l.FirstTokenMs)
		}
	}
	for i, h := range hours {
		h.FirstTokenP50 = percentile(first[i], 50)
		h.FirstTokenP95 = percentile(first[i], 95)
		h.LatencyP50 = percentile(total[i], 50)
	}
}

// firstTokenAvg 返回 lat 里有首字的请求的平均首字（四舍五入到毫秒），没有时为 nil。
func firstTokenAvg(lat []store.UsageLatency) *int64 {
	var sum, n int64
	for _, l := range lat {
		if l.FirstTokenMs != nil {
			sum += *l.FirstTokenMs
			n++
		}
	}
	if n == 0 {
		return nil
	}
	avg := (sum + n/2) / n
	return &avg
}

// rateAvg 返回 lat 里计入速率的请求的平均速率（Token/秒，口径见 store.RateMinTokens），没有时为 nil。
func rateAvg(lat []store.UsageLatency) *float64 {
	var tokens, ms int64
	for _, l := range lat {
		if t, d, ok := l.RateSample(); ok {
			tokens += t
			ms += d
		}
	}
	return store.RateOf(tokens, ms)
}

// fillHealthLatency 按格算成功请求的平均首字和平均速率，填进 buckets（从 since 起每 healthBucket 一格）。
func fillHealthLatency(buckets []healthBucketView, since int64, lat []store.UsageLatency) {
	step := healthBucket.Milliseconds()
	parts := make([][]store.UsageLatency, len(buckets))
	for _, l := range lat {
		i := (l.CreatedAt - since) / step
		if i < 0 || i >= int64(len(buckets)) {
			continue
		}
		parts[i] = append(parts[i], l)
	}
	for i := range buckets {
		buckets[i].FirstTokenAvg = firstTokenAvg(parts[i])
		buckets[i].RateAvg = rateAvg(parts[i])
	}
}

// percentile 返回第 p 百分位（最近秩法：排序后第 ⌈p/100·n⌉ 个），没有样本时为 nil。会给 vals 排序。
func percentile(vals []int64, p int) *int64 {
	if len(vals) == 0 {
		return nil
	}
	slices.Sort(vals)
	k := (p*len(vals) + 99) / 100
	v := vals[max(k, 1)-1]
	return &v
}

// healthBuckets 把按格、结果、失败分类汇总的请求数整理成从 since 起连续的 24 小时（96 格）。source 给失败分类的来源。
func healthBuckets(since int64, counts []store.HealthCount, source func(kind string) string) []healthBucketView {
	step := healthBucket.Milliseconds()
	n := int((24 * time.Hour).Milliseconds() / step)
	out := make([]healthBucketView, n)
	for i := range out {
		out[i].Start = since + int64(i)*step
	}
	for _, c := range counts {
		i := (c.Bucket - since) / step
		if i < 0 || i >= int64(n) {
			continue
		}
		b := &out[i]
		switch {
		case c.OK:
			b.Success += c.Count
		case relay.CallerFailure(c.Kind):
			b.Caller += c.Count
		case source(c.Kind) == relay.SourceGateway, source(c.Kind) == relay.SourceNetwork:
			b.Local += c.Count
		default: // 上游，以及没有分类的老记录
			b.Upstream += c.Count
		}
	}
	return out
}

// accountUsage 给各账号今日的用量配上名称、邮箱、订阅档位和进行中的请求数。
func accountUsage(stats []*store.AccountUsageStat, accounts []*store.Account, inflight map[int64]int) []accountUsageView {
	byID := make(map[int64]*store.Account, len(accounts))
	for _, a := range accounts {
		byID[a.ID] = a
	}
	out := make([]accountUsageView, 0, len(stats))
	for _, st := range stats {
		v := accountUsageView{AccountUsageStat: *st, InFlight: inflight[st.AccountID]}
		if a := byID[st.AccountID]; a != nil {
			v.Name, v.Email, v.Plan, v.Tier = a.Name, a.Email, a.Plan, a.Tier
			if v.Name == "" {
				v.Name = pool.Label(a)
			}
		}
		out = append(out, v)
	}
	return out
}

// accountClass 是账号此刻在号池里的状态，互斥，按停用、暂停、冷却中、预热中、可用的顺序判断。
type accountClass int

const (
	classDisabled  accountClass = iota // 停用：被上游停用、Key 无效、手动停用
	classPaused                        // 暂停：代理连不上或已停用，或只用绑定代理的账号时没绑代理
	classCooling                       // 有模型在冷却，或有额度窗口用到了调度上限（其它模型照常可用）
	classWarming                       // 新号预热中
	classAvailable                     // 能接请求、没有模型在冷却
)

// 账号页筛选和概览号池状态用的四类（accountView.State）：正常（可用和预热中）、冷却中、暂停、待处理（停用）。
const (
	stateOK      = "ok"
	stateCooling = "cooling"
	statePaused  = "paused"
	statePending = "pending"
)

func (c accountClass) state() string {
	switch c {
	case classDisabled:
		return statePending
	case classPaused:
		return statePaused
	case classCooling:
		return stateCooling
	default:
		return stateOK
	}
}

// classifyAccount 判断账号此刻的状态：snap 只用到冷却、代理暂停和预热，requireProxy 是"只用绑定代理的账号"。
// 套餐额度用完、没在扣点数接着用的账号算冷却（号池到重置为止不派）。账号页和概览共用，两处的数字对得上。
func classifyAccount(a *store.Account, snap accountSnapshot, requireProxy bool) accountClass {
	_, proxyPaused := snap.paused[a.ID]
	_, warming := snap.warmup[a.ID]
	now := time.Now()
	exhausted, onCredits := planState(a, upstream.UnmarshalQuota(a.QuotaJSON), now)
	switch {
	case !a.Enabled():
		return classDisabled
	case proxyPaused, a.ProxyDisabled, requireProxy && a.ProxyID == 0:
		return classPaused
	case len(snap.cooldowns[a.ID]) > 0, len(quotaCapped(a, now)) > 0, exhausted && !onCredits:
		return classCooling
	case warming:
		return classWarming
	default:
		return classAvailable
	}
}

// poolStatus 统计号池里各状态的账号数和并发上限之和，只读内存。
func (s *Service) poolStatus(accounts []*store.Account, inflight map[int64]int) poolView {
	policy := s.relay.Policy()
	snap := accountSnapshot{cooldowns: s.relay.Cooldowns(), paused: s.relay.Paused(), warmup: s.relay.WarmupStatus()}
	v := poolView{Total: len(accounts)}
	for _, n := range inflight {
		v.InFlight += n
	}
	for _, a := range accounts {
		switch classifyAccount(a, snap, policy.RequireProxy) {
		case classDisabled:
			v.Disabled++
			switch a.DisabledReason {
			case relay.ReasonSuspended:
				v.Banned++
			case relay.ReasonUnauthorized:
				v.TokenInvalid++
			}
			continue
		case classPaused:
			v.Paused++
			continue
		case classCooling:
			v.Cooling++
		case classWarming:
			v.Warming++
		default:
			v.Available++
		}
		limit := s.relay.ConcurrencyLimit(a.ID)
		if warm, ok := snap.warmup[a.ID]; ok && warm.Limit > 0 && warm.Limit < limit {
			limit = warm.Limit
		}
		v.Slots += limit
		if v.LimitMin == 0 || limit < v.LimitMin {
			v.LimitMin = limit
		}
		v.LimitMax = max(v.LimitMax, limit)
	}
	return v
}
