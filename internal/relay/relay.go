// Package relay 是与入站协议无关的执行层：选号、取令牌、发请求、按上游失败换号重试、冷却或停用账号、写用量记录。
//
// 入站协议负责解析和回写 HTTP，把请求整理成 Responses 请求体（中间格式）后交给它；失败时拿到类型化的 *Error，
// 据此决定返回码和 Retry-After。上游的差异都在 upstream.Upstream 后面，这里不出现某个上游的特例。
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

const (
	// 没有账号的目录里有请求的模型时刷新模型目录，最多每 catalogRefreshInterval 一次。发起请求的客户端在等它，
	// 所以各账号并发拉取（最多 catalogRefreshParallel 个同时），整体最多 catalogRefreshTimeout。
	catalogRefreshInterval = 5 * time.Minute
	catalogRefreshTimeout  = 20 * time.Second
	catalogRefreshParallel = 4
	errorBodyLimit         = 1 << 20
	// imageBodyLimit 是生图、改图响应体的上限：图片是 base64，一张大图几 MB，一次可以要多张。
	imageBodyLimit = 256 << 20
)

// ErrNoAccount 表示当前没有可用账号。
var ErrNoAccount = pool.ErrNoAccount

// ErrModelNotFound 表示没有账号的目录里有请求的模型。
var ErrModelNotFound = pool.ErrModelNotFound

// Relay 持有号池、上游适配和出口。
type Relay struct {
	up upstream.Upstream
	// plans 是适配列出的套餐（按套餐的默认并发上限），没列时为 nil。
	plans   []upstream.Plan
	upKinds map[string]bool // 适配特有的失败分类（见 failures.go）
	routes  *outbound.Routes
	pool    *pool.Pool
	store   *store.Store
	enc     store.Encryptor
	usage   *usageWriter
	// capture 是失败请求正文的后台保存（默认关，见 capture.go）。
	capture *capturer
	quota   *quotaRefresher // 后台额度刷新，StartQuotaRefresh 后非空
	opener  *windowOpener   // 后台开窗，StartWindowOpen 后非空
	// resetAuto 是后台自动使用额度重置卡，StartResetAuto 后非空。
	resetAuto *resetAuto
	// onUsage 在每条用量记录排队落库前调用（API Key 的 Token 上限计数用），SetUsageHook 在开始服务前设置。
	onUsage func(*store.UsageRecord)
	// prices 按模型价格算用量的费用，SetPricing 在开始服务前设置；为 nil 时不算。
	prices *pricing.Service

	affinity *affinityStore // 会话粘性：对话上次用的账号
	// keyLimits 是 API Key 的并发和每分钟请求数计数（见 keylimit.go）。
	keyLimits *keyLimiter
	tokens    *tokenCache // 各账号的访问令牌（见 token.go）
	// quotaHeaders 是响应头里的额度落库的限频和后台写（见 quotaheader.go）。
	quotaHeaders *quotaHeaders
	// creditRechecks 是额度用完后重查点数的限频（见 credits.go）。
	creditRechecks *creditRechecks
	// samples 是额度预测用的额度读数（见 quotasample.go）。
	samples *quotaSamples
	// catalogTags 是按生成响应里的目录版本标记刷新模型目录（见 catalogtag.go）。
	catalogTags *catalogTags

	// onEvent 是值得告警的事件回调（见 events.go），SetEventHandler 在开始服务前设置；为 nil 时不通知。
	onEvent func(Event)
	// pause 是封禁后的全池暂停（见 poolpause.go），pauseMu 串行化开始、延长和结束，pauseTimer 到时结束它。
	pause      atomic.Pointer[PoolPause]
	pauseMu    sync.Mutex
	pauseTimer *time.Timer

	// cfg 是运行时配置快照（见 config.go），cfgMu 串行化修改。
	cfgMu sync.Mutex
	cfg   atomic.Pointer[runtimeConfig]

	// catalogMu 串行化目录刷新，lastCatalogRefresh 用于限频。
	catalogMu          sync.Mutex
	lastCatalogRefresh time.Time

	// resetting 是正在用额度重置卡的账号（见 resetcredit.go）：同一个账号一次只用一张。
	resetting sync.Map

	// quiz 是降智检测的任务（见 quiz.go）。
	quiz quizRunner
}

// SetUsageHook 设置每条用量记录排队落库前的回调，只能在开始服务前调用一次。回调在请求路径上同步执行，要快。
func (r *Relay) SetUsageHook(fn func(*store.UsageRecord)) {
	r.onUsage = fn
}

// SetPricing 设置算用量费用的价格服务，只能在开始服务前调用一次。
func (r *Relay) SetPricing(p *pricing.Service) {
	r.prices = p
}

// New 构造执行层并启动用量写协程，设置为 DefaultPolicy。号池为空，使用前需调用 Reload 和 LoadCooldowns；
// 用完调用 Close。
func New(up upstream.Upstream, routes *outbound.Routes, st *store.Store, enc store.Encryptor) *Relay {
	r := &Relay{up: up, upKinds: adapterKinds(up), plans: upstream.Plans(up), routes: routes, pool: pool.New(st, enc), store: st, enc: enc, usage: newUsageWriter(st),
		capture: newCapturer(st), affinity: newAffinityStore(affinityLimit), keyLimits: newKeyLimiter(), tokens: newTokenCache(),
		quotaHeaders: newQuotaHeaders(), creditRechecks: newCreditRechecks(), samples: newQuotaSamples(), catalogTags: newCatalogTags()}
	r.cfg.Store(&runtimeConfig{})
	r.SetPolicy(DefaultPolicy())
	r.startCatalogTags()
	return r
}

// Upstream 返回上游适配（管理端导入、同步账号用）。
func (r *Relay) Upstream() upstream.Upstream {
	return r.up
}

// Routes 返回各出口的 HTTP 客户端（管理端导入、同步账号用，代理变更后丢掉旧的）。
func (r *Relay) Routes() *outbound.Routes {
	return r.routes
}

// Accounts 返回号池里的启用账号（内存快照，含加载时解析好的额度窗口）。
func (r *Relay) Accounts() []*pool.Account {
	return r.pool.Accounts()
}

// Reload 从库重新加载号池。启动时和账号变更落库后调用。
func (r *Relay) Reload(ctx context.Context) error {
	return r.pool.Reload(ctx)
}

// LoadCooldowns 从库读回未过期的冷却。启动时调用一次。
func (r *Relay) LoadCooldowns(ctx context.Context) error {
	return r.pool.LoadCooldowns(ctx)
}

// Cooldowns 返回生效中的冷却，按账号分组。
func (r *Relay) Cooldowns() map[int64][]pool.CooldownInfo {
	return r.pool.Cooldowns()
}

// Close 停止降智检测、后台额度和目录刷新、接收用量记录和失败请求正文，等排队的写完；ctx 到期则不再等待。应在 HTTP 服务停止后调用。
func (r *Relay) Close(ctx context.Context) error {
	r.stopQuiz(ctx)
	r.stopQuotaRefresh(ctx)
	r.stopWindowOpen(ctx)
	r.stopResetAuto(ctx)
	r.stopCatalogTags(ctx)
	r.stopPauseTimer()
	r.quotaHeaders.close(ctx)
	r.creditRechecks.close(ctx)
	r.samples.close(ctx)
	err := r.usage.Close(ctx)
	if cerr := r.capture.close(ctx); err == nil {
		err = cerr
	}
	return err
}

// Paused 返回因代理连不上暂停调度的账号和截止时间。
func (r *Relay) Paused() map[int64]time.Time {
	return r.pool.Paused()
}

// InFlight 返回各账号当前进行中的生成请求数（账号 ID → 并发占用，为 0 的不在表里）。
func (r *Relay) InFlight() map[int64]int {
	return r.pool.InFlightAll()
}

// WarmupStatus 返回还在新号预热的账号（账号 ID → 预热情况）；预热关闭时为 nil。
func (r *Relay) WarmupStatus() map[int64]pool.WarmupState {
	return r.pool.WarmupStatus(time.Now())
}

// Models 返回 scope 里启用账号模型目录的并集（scope 为空时是整个号池）。
func (r *Relay) Models(scope pool.Scope) []upstream.Model {
	return r.pool.Models(scope)
}

// NativeModels 返回 scope 里启用账号目录中有原样对象的模型（官方 Codex CLI 取模型目录时用，见 pool.NativeModels）。
func (r *Relay) NativeModels(scope pool.Scope) []upstream.Model {
	return r.pool.NativeModels(scope)
}

// KnownModel 报告号池目录里有没有这个模型，只查内存、不刷新目录。
// 模型别名解析用它判断客户端的模型名要不要映射。
func (r *Relay) KnownModel(requested string) bool {
	return r.HasModel(nil, requested)
}

// HasModel 报告 scope 里的账号目录有没有这个模型，只查内存、不刷新目录。
// 下游模型列表列别名时用它判断目标在不在，列一次模型不会因为某个目标不存在去请求上游。
func (r *Relay) HasModel(scope pool.Scope, requested string) bool {
	id := strings.TrimSpace(requested)
	if id == "" {
		return false
	}
	_, ok := r.pool.Lookup(scope, id)
	return ok
}

// ModelInfo 在整个号池的账号目录里找模型，返回模型信息（推理强度档位等），只查内存、不刷新目录。
func (r *Relay) ModelInfo(requested string) (upstream.Model, bool) {
	return r.pool.Lookup(nil, strings.TrimSpace(requested))
}

// LookupModel 在 scope 里的账号目录中找请求的模型，返回模型信息。找不到时先刷新模型目录（限频）再试一次。
func (r *Relay) LookupModel(ctx context.Context, scope pool.Scope, requested string) (upstream.Model, bool) {
	id := strings.TrimSpace(requested)
	if id == "" {
		return upstream.Model{}, false
	}
	if m, ok := r.pool.Lookup(scope, id); ok {
		return m, true
	}
	if r.refreshCatalogs(ctx, id, "没有账号支持该模型") {
		return r.pool.Lookup(scope, id)
	}
	return upstream.Model{}, false
}

// acquire 在 scope 里按选号要求 need 选号并占用并发名额，并发都满时最多等 wait。没有账号的目录里有这个模型时先刷新
// 模型目录（限频）再选一次（不按目录选的要求不刷新）。refreshed 记录本次请求是否已经尝试过刷新，避免换号重试时重复
// 刷新。tried 是本次请求已经试过的账号，prefer 是会话粘性优先的账号（0 表示没有），waitPrefer 为 true（严格粘性）时
// 它只是并发已满就先等它的名额。
func (r *Relay) acquire(ctx context.Context, scope pool.Scope, need pool.Need, tried map[int64]bool, prefer int64, waitPrefer bool, refreshed *bool, wait time.Duration) (*pool.Lease, error) {
	lease, err := r.pool.AcquireFor(ctx, scope, need, tried, prefer, waitPrefer, wait)
	if errors.Is(err, ErrModelNotFound) && need.Accept == nil && !*refreshed {
		*refreshed = true
		if r.refreshCatalogs(ctx, need.Model, "没有账号支持该模型") {
			lease, err = r.pool.AcquireFor(ctx, scope, need, tried, prefer, waitPrefer, wait)
		}
	}
	return lease, err
}

// need 是请求的选号要求：生成按账号的模型目录找模型；生图、改图的模型不在目录里，只派给上游适配认为能生图的账号
// （见 upstream.Imager）。
func (r *Relay) need(req Request) pool.Need {
	n := pool.Need{Model: req.Model}
	if req.Op.Image() {
		im, ok := r.up.(upstream.Imager)
		n.Accept = func(a *pool.Account) bool { return ok && im.CanImage(a.Plan) }
	}
	return n
}

// CanImage 报告上游能不能生图、改图（适配实现了 upstream.Imager）。不能时入站不开 Images 接口。
func (r *Relay) CanImage() bool {
	_, ok := r.up.(upstream.Imager)
	return ok
}

// CanImageIn 报告 scope 里有没有能生图的启用账号（只查内存）。下游模型列表据此决定列不列图片模型。
func (r *Relay) CanImageIn(scope pool.Scope) bool {
	im, ok := r.up.(upstream.Imager)
	return ok && r.pool.Any(scope, func(a *pool.Account) bool { return im.CanImage(a.Plan) })
}

// ImageModel 返回客户端没填模型时用的生图模型（见 upstream.Imager），上游不能生图时为空。
func (r *Relay) ImageModel() string {
	if im, ok := r.up.(upstream.Imager); ok {
		return im.ImageModel()
	}
	return ""
}

// refreshCatalogs 重新拉取各账号的模型目录，落库并刷新号池，返回目录是否可能有变化。
// 最多每 catalogRefreshInterval 刷新一次；并发请求共用一次刷新：等锁期间别人刚刷新完的，直接用新目录。
// 不随请求取消，避免刷新到一半被打断。
func (r *Relay) refreshCatalogs(ctx context.Context, requested, reason string) bool {
	waitStart := time.Now()
	r.catalogMu.Lock()
	defer r.catalogMu.Unlock()
	if r.lastCatalogRefresh.After(waitStart) {
		return true
	}
	if time.Since(r.lastCatalogRefresh) < catalogRefreshInterval {
		return false
	}
	defer func() { r.lastCatalogRefresh = time.Now() }()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogRefreshTimeout)
	defer cancel()
	accounts := r.pool.Accounts()
	slog.InfoContext(ctx, "刷新模型目录", "reason", reason, "model", requested, "accounts", len(accounts))
	var updated atomic.Int32
	var wg sync.WaitGroup
	slots := make(chan struct{}, catalogRefreshParallel)
	for _, a := range accounts {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if r.refreshAccountCatalog(ctx, a) {
				updated.Add(1)
			}
		})
	}
	wg.Wait()
	if updated.Load() == 0 {
		return false
	}
	if err := r.pool.Reload(ctx); err != nil {
		slog.ErrorContext(ctx, "刷新号池失败", "err", err)
		return false
	}
	r.pool.ReconcileCooldowns(ctx)
	return true
}

// refreshAccountCatalog 拉取一个账号的模型目录并落库，返回是否写入了新目录。失败只记日志。
func (r *Relay) refreshAccountCatalog(ctx context.Context, a *pool.Account) bool {
	snap, changed, err := r.refreshAccount(ctx, a.Account, upstream.PartModels, false)
	if err != nil {
		slog.WarnContext(ctx, "刷新模型目录失败", "account_id", a.ID, "err", err)
		return false
	}
	return changed && len(snap.Models) > 0
}

// SyncAccount 经账号的出口向上游同步全部快照（邮箱、套餐、模型目录、额度）并落库，记同步时间；不重新加载号池。
// 停用的账号也能同步。上游拒绝时返回 *upstream.Failure。
func (r *Relay) SyncAccount(ctx context.Context, a *store.Account) (upstream.Snapshot, error) {
	snap, _, err := r.refreshAccount(ctx, a, upstream.PartModels|upstream.PartQuota, true)
	return snap, err
}

// Route 按账号的出口和画像指纹取出网路由。适配给出 TLS 指纹时（实现 upstream.Fingerprinter），出网握手复刻官方客户端，
// 同出口同指纹的连接才复用；否则等同直接 Get（Go 默认 TLS），模拟上游和测试走这条。管理端导入、登录添加还没有账号时
// 传零值 Account（适配的默认画像），重新授权时传目标账号。
func (r *Relay) Route(proxy string, acc upstream.Account) (*outbound.Route, error) {
	if fp, ok := r.up.(upstream.Fingerprinter); ok {
		httpFP, wsFP := fp.Fingerprints(acc)
		return r.routes.GetFP(proxy, httpFP, wsFP)
	}
	return r.routes.Get(proxy)
}

// refreshAccount 经账号的出口向上游刷新快照（what）并落库（synced 时记同步时间），返回快照和是否写了库。不记日志。
// 上游拒绝了缓存的令牌时强制刷新令牌再试一次。后台刷新（synced 为 false）被上游明确拒绝时停用账号（见 disableRefused），
// 手动同步由管理端处理。
func (r *Relay) refreshAccount(ctx context.Context, a *store.Account, what upstream.Parts, synced bool) (upstream.Snapshot, bool, error) {
	var snap upstream.Snapshot
	err := r.withToken(ctx, a, func(hc *http.Client, acc upstream.Account, token string) error {
		var err error
		snap, err = r.up.Refresh(ctx, hc, acc, token, what)
		return err
	})
	if err != nil {
		if !synced {
			r.disableRefused(ctx, a, err)
		}
		return snap, false, err
	}
	rec := SnapshotRecord(snap)
	if rec.Email == "" && rec.Plan == "" && rec.Tier == "" && rec.PlanExpiresAt == 0 && rec.ModelsJSON == "" && rec.QuotaJSON == "" && rec.ResetCredits == nil && rec.CreditsJSON == "" && !synced {
		return snap, false, nil
	}
	if err := r.store.SaveModelNatives(ctx, rec.Natives); err != nil {
		return snap, false, fmt.Errorf("保存失败：%w", err)
	}
	if err := r.store.UpdateAccountSnapshot(ctx, a.ID, rec, synced); err != nil {
		return snap, false, fmt.Errorf("保存失败：%w", err)
	}
	if snap.Quota != nil {
		r.noteQuotaSamples(ctx, a.ID, snap.Quota, time.Now(), false)
	}
	// 启用的账号从付费套餐降成 Free：订阅到期没续上。a 是刷新前的账号，降级后库里已是 Free，只报这一次。
	if a.Enabled() && a.Tier != "" && a.Tier != upstream.TierFree && snap.Tier == upstream.TierFree {
		e := Event{Type: EventPlanExpired, AccountID: a.ID, Plan: a.Plan}
		if !snap.PlanExpires.IsZero() {
			e.Until = snap.PlanExpires
		} else if a.PlanExpiresAt > 0 {
			e.Until = time.UnixMilli(a.PlanExpiresAt)
		}
		r.emit(e)
	}
	return snap, true, nil
}

// SnapshotRecord 把上游快照换成落库的形态。空的模型目录不写：会让账号变成"放行任何模型"。
func SnapshotRecord(s upstream.Snapshot) store.AccountSnapshot {
	rec := store.AccountSnapshot{Email: s.Email, Plan: s.Plan, Tier: s.Tier, ResetCredits: s.ResetCredits,
		CreditsJSON: upstream.MarshalCredits(s.Credits)}
	if !s.PlanExpires.IsZero() {
		rec.PlanExpiresAt = s.PlanExpires.UnixMilli()
	}
	if len(s.Models) > 0 {
		rec.ModelsJSON, rec.ModelsTag, rec.Natives = upstream.MarshalModels(s.Models), s.ModelsTag, upstream.ModelNatives(s.Models)
	}
	if s.Quota != nil {
		rec.QuotaJSON = upstream.MarshalQuota(s.Quota)
	}
	return rec
}

// Request 是一次生成请求。
type Request struct {
	// Op 是请求的种类：零值是生成；生图、改图（upstream.OpImageGeneration 等）的 Body 是 OpenAI Images 的 JSON
	// 请求体，Response.Body 是 Images 的 JSON 响应，不流式。
	Op upstream.Op
	// Body 是客户端的 Responses 请求体（中间格式，入站已转好），Model 是要用的模型名（已经过模型别名解析，
	// 和 Body 里的可能不同，以它为准）。
	Body  []byte
	Model string
	// RequestModel 是客户端请求的原始模型名，记进用量；为空时同 Model。
	RequestModel string
	// Reasoning 是请求的推理强度（Responses 的 reasoning.effort），记进用量。
	Reasoning string
	// ServiceTier 是请求的服务档位（Responses 的 service_tier，见 NormalizeServiceTier），记进用量、按它计价。
	ServiceTier string
	// Protocol 是入站接口（store.ProtocolOpenAIResponses 等），记进用量。
	Protocol string
	Stream   bool
	APIKeyID int64
	// Groups 是 API Key 限定的账号分组：只在这些分组的账号里选号，空表示不限（见 pool.Scope）。
	Groups []int64
	// ClientIP、UserAgent 是调用方的 IP 和 User-Agent，记进用量。
	ClientIP  string
	UserAgent string
	// Session 是客户端给的会话标识（会话头、prompt_cache_key 等），会话粘性按它认对话；为空时不粘。
	// SessionSource 是它的来源（store.SessionClaudeCode 等），记进用量详情。
	Session       string
	SessionSource string
	// Thread 是会话里子线程自己的标识（如 Codex CLI 的子代理、审查，入站认出，见 server.withCodexThread），为空时不是子线程。
	// 子线程跟着 Session 这个会话的账号走：不分模型，会话还没有绑定时由它绑上，已有的绑定不改（只有主对话自己会改绑）；
	// 交给上游的对话标识按 Thread 算，各自用自己的连接和续接。
	Thread string
	// Replayed 是入站把历史里几条回复换回了上游的原始输出（见 server 的 replay.go），记进用量详情。
	Replayed int
	// ContentKey 是没有会话标识时按对话开头的内容算的指纹（入站给，见 server.contentKey）：会话粘性和交给上游的对话标识
	// 按它认对话。开头一字不差的不同对话也会认成一个，所以只按优先粘（见 waitPrefer）。
	ContentKey string
	// Header 是客户端的请求头（已去掉下游的鉴权头和 Cookie），原样交给上游适配（见 upstream.Request.Header）。
	Header http.Header
	// ClientWebSocket 为 true 时客户端经 WebSocket 连进来（见 upstream.Request.ClientWebSocket），记进用量详情。
	ClientWebSocket bool
	// KeyLimits 是 API Key 的并发和每分钟请求数上限（见 keylimit.go），按 APIKeyID 计数。
	KeyLimits KeyLimits
}

// clientTransport 返回客户端的连接方式（store.TransportHTTP 等），记进用量详情。
func (req Request) clientTransport() string {
	if req.ClientWebSocket {
		return store.TransportWebSocket
	}
	return store.TransportHTTP
}

// requestModel 返回记进用量的请求模型：客户端原始的模型名。
func (req Request) requestModel() string {
	if req.RequestModel != "" {
		return req.RequestModel
	}
	return req.Model
}

// Response 是一次成功（2xx）的生成调用，Body 是 Responses 形态（非流式为响应对象的 JSON，流式为 SSE 事件）；
// 生图、改图是 Images 的 JSON 响应。
// 调用方读完 Body 后必须调用 Close：归还账号的并发名额，写入用量记录。
type Response struct {
	Status int
	Body   io.Reader
	// Header 是适配要回给客户端的响应头（见 upstream.Call.ClientHeader），没有时为 nil。
	Header http.Header

	relay     *Relay
	cfg       *runtimeConfig // 这次请求用的配置快照
	req       Request
	requestID string
	trace     *trace
	call      *call
	closed    bool
	// release 归还 API Key 的执行名额（见 keylimit.go），为 nil 时不用归还。
	release func()
	// clientDone 是客户端请求的 ctx.Done()：流式没读完就关闭时据此区分客户端断开和上游断开。
	clientDone <-chan struct{}
}

// Close 关闭上游响应、归还并发名额并写入用量记录，重复调用无副作用。
func (resp *Response) Close() error {
	if resp.closed {
		return nil
	}
	resp.closed = true
	err := resp.call.up.Body.Close()
	resp.call.lease.Release()
	if resp.release != nil {
		resp.release()
	}
	resp.relay.recordUsage(resp)
	return err
}

// clientGone 报告客户端是否已经断开（请求的 ctx 已取消）。
func (resp *Response) clientGone() bool {
	select {
	case <-resp.clientDone:
		return true
	default:
		return false
	}
}

// check 检查请求齐不齐（入站已经校验过，这里兜底）；不齐时记一条用量并返回 400。
func (r *Relay) check(ctx context.Context, req Request, start time.Time) *Error {
	msg := ""
	switch {
	case len(req.Body) == 0:
		msg = "missing request body"
	case strings.TrimSpace(req.Model) == "":
		msg = "model: field required"
	default:
		return nil
	}
	r.RecordRejected(ctx, req, start, http.StatusBadRequest, KindInvalidRequest, msg)
	return &Error{Status: http.StatusBadRequest, Code: "INVALID_ARGUMENT", Message: msg}
}

// Generate 选号并调用上游生成，成功时返回 2xx 的 Response；失败时返回 *Error。
//
// 非 2xx 按 decide 分类：限流、5xx、容量不足冷却后换号重试，最多 Policy.MaxAttempts 次；
// 403 和请求本身的错误（4xx）不换号，改写后返回；凭据失效、账号被封的账号会被停用。连接失败也换号，
// 请求没发到上游（连不上代理或上游、TLS 握手失败）时先在同一账号上重试（见 Policy.ConnectRetries）。
// 流式先读到第一个事件才返回、非流式读完整个事件流才返回（见 firstFrame），这之前的错误也按上面的规则换号。
// 请求的模型按各账号目录找，没有账号的目录里有时先刷新目录，仍不行返回 404。生图、改图只派给能生图的账号（见 need），
// 读完上游的整个响应才返回，之前的读取失败也换号；没有能生图的账号时返回 403。
//
// API Key 设了并发、每分钟请求数上限时先取 Key 的执行名额（见 keylimit.go），取不到时返回 429；名额在 Response.Close
// 或失败返回时归还。一条用户消息的文字超过适配给的上限时不选号、不发上游，返回 400（见 inputlimit.go）。
func (r *Relay) Generate(ctx context.Context, req Request) (*Response, error) {
	start := time.Now()
	// 封禁后全池暂停中：不选号，直接拒绝。
	if err := r.rejectIfPaused(ctx, req, start); err != nil {
		return nil, err
	}
	cfg := r.config() // 整个请求（含换号重试）用同一份配置
	if err := r.check(ctx, req, start); err != nil {
		return nil, err
	}
	if err := r.checkInput(ctx, req, start); err != nil {
		return nil, err
	}
	release, keyWait, rej, err := r.keyLimits.admit(ctx, req.APIKeyID, req.KeyLimits, cfg.policy.KeyQueue, cfg.policy.KeyQueueWait)
	switch {
	case err != nil:
		r.recordKeyRejected(ctx, req, start, keyWait, StatusClientClosed, KindCanceled, "客户端在拿到结果前断开")
		return nil, errUnavailable(err)
	case rej != nil:
		slog.InfoContext(ctx, "API Key 的请求限制拒绝了请求", "key_id", req.APIKeyID, "kind", rej.kind, "waited", keyWait)
		r.recordKeyRejected(ctx, req, start, keyWait, rej.err.Status, rej.kind, rej.err.Message)
		return nil, rej.err
	}
	resp, err := r.generate(ctx, req, cfg, &trace{start: start, client: req.clientTransport(), keyWait: keyWait, replayed: req.Replayed,
		image: imageRequest(req.Op, req.Body)})
	if err != nil {
		release()
		return nil, err
	}
	resp.release = release
	return resp, nil
}

// generate 是 Generate 取到 Key 名额以后的部分：选号、发请求、按失败换号重试。
func (r *Relay) generate(ctx context.Context, req Request, cfg *runtimeConfig, tr *trace) (*Response, error) {
	start := tr.start
	scope := pool.Scope(req.Groups)
	model := req.Model
	need := r.need(req)
	p := cfg.policy
	refreshed := false
	tried := map[int64]bool{}
	// 会话粘性：同一对话优先用绑定的账号。
	stickyKey, stickySource := "", ""
	var prefer int64
	if p.Sticky != StickyOff {
		if stickyKey, stickySource = affinityKey(req); stickyKey != "" {
			prefer = r.boundAccount(req, stickyKey, start, p.StickyTTL)
		}
	}
	var last *failure
	var minCooldown time.Duration
	// readyAt 是这一轮里试过的账号冷却最早结束的时间（试过的账号不参与选号，号池给的最早恢复时间不含它们），
	// waitLeft 是还能等冷却的时间，见 waitCooldown。
	var readyAt time.Time
	waitLeft := p.CooldownWait
	// delayNext > 0 时，下一次换号重试前先等这么久：瞬时 429 后避免一秒内把每个账号都打一遍（见 Policy.RateLimitRetryDelay）。
	var delayNext time.Duration
	// lastUpstream 是最近一次换号重试前的上游失败，最终失败时据此补记一条用量。
	var lastUpstream *call
	var lastErr upstream.Failure
	// unsent 记各账号在这次请求里因没把请求发到上游重试了几次，满 Policy.ConnectRetries 后才暂停或换号。
	unsent := map[int64]int{}
	// reauthed 记这次请求里因上游拒绝访问令牌而强制刷新过的账号：每个账号只刷新重试一次。
	reauthed := map[int64]bool{}
	// held 非 nil 时下一轮沿用这个账号（没发到上游、令牌刷新后、上游暂时忙的同号重试；等待期间并发名额不归还），
	// backoffs 记各账号在这次请求里因上游暂时忙重试了几次（见 sameAccountWait）。同号重试不算在 MaxAttempts 里
	// （try 不加），n 是尝试的序号（用量详情、日志用）。
	var held *pool.Lease
	backoffs := map[int64]int{}
	n := 0
	fail := func(err *Error) (*Response, error) {
		if lastUpstream != nil {
			r.recordFailure(ctx, req, tr, lastUpstream, lastErr)
		} else {
			r.recordNoResponse(ctx, req, tr, err)
		}
		return nil, err
	}
	// canceled 结束客户端已经取消的请求：不再换号，按取消记一条用量（499），之前的上游失败只留在尝试列表里。
	canceled := func() (*Response, error) {
		err := errUnavailable(ctx.Err())
		r.recordNoResponse(ctx, req, tr, err)
		return nil, err
	}
	for try := 1; try <= p.MaxAttempts; try++ {
		n++
		if delayNext > 0 {
			if !sleepCtx(ctx, delayNext) {
				return canceled()
			}
			delayNext = 0
		}
		attemptStart := time.Now()
		var lease *pool.Lease
		var err error
		if held != nil {
			lease, held = held, nil
		} else {
			lease, err = r.acquire(ctx, scope, need, tried, prefer, waitPrefer(p, stickySource), &refreshed, p.SlotWait)
			// 选不到账号、而最早恢复的账号很快就能用：等到那时再选一轮，试过的账号也重新参与。
			for err != nil && waitCooldown(ctx, err, readyAt, &waitLeft, tr, model) {
				clear(tried)
				readyAt = time.Time{}
				attemptStart = time.Now()
				lease, err = r.acquire(ctx, scope, need, tried, prefer, waitPrefer(p, stickySource), &refreshed, p.SlotWait)
			}
		}
		acquireDur := time.Since(attemptStart)
		if err != nil {
			if errors.Is(err, ErrModelNotFound) {
				if req.Op.Image() {
					slog.WarnContext(ctx, "没有能生图的账号", "model", model)
					return fail(errNoImageAccount())
				}
				slog.WarnContext(ctx, "没有账号支持该模型", "model", model)
				return fail(errModelNotFound(req.requestModel()))
			}
			if ctx.Err() != nil {
				return canceled()
			}
			slog.WarnContext(ctx, "没有可用账号", "model", model, "try", n, "err", err)
			r.noteNoAccount(req.requestModel(), req.Groups, err, readyAt)
			return fail(exhaustedError(err, last, minCooldown))
		}
		tried[lease.Account.ID] = true
		if stickyKey != "" {
			tr.affinity = r.affinityDetail(scope, prefer, lease, stickySource, need, req.Op.Image() || req.Thread != "")
		}
		log := slog.With("account_id", lease.Account.ID, "model", model, "stream", req.Stream, "try", n)
		log.DebugContext(ctx, "选号", "affinity", lease.Affinity)

		up, err := r.callAccount(ctx, cfg, lease, req)
		if err != nil {
			id := lease.Account.ID
			if ctx.Err() == nil && outbound.IsNotSent(err) && unsent[id] < p.ConnectRetries {
				// 请求没发到上游（代理或上游偶发连不上、TLS 握手超时）：上游没收到，不计量。不暂停账号，稍等在同一账号上再试。
				unsent[id]++
				r.pool.NoteFailure(id)
				last = &failure{err: err}
				kind := KindTransport
				if outbound.IsProxyError(err) {
					kind = KindProxy
					r.noteProxyError(lease.Account)
				}
				log.WarnContext(ctx, "请求没发到上游，稍后同号重试", "kind", kind, "delay", unsentRetryDelay, "retry", unsent[id], "err", err)
				tr.add(n, lease, attemptStart, 0, kind, err.Error(), 0)
				if !sleepCtx(ctx, unsentRetryDelay) {
					lease.Release()
					return canceled()
				}
				held = lease
				try--
				continue
			}
			lease.Release()
			if ctx.Err() != nil {
				// 客户端断开不是账号的问题：不暂停账号（连代理时被取消也报 proxyconnect），不换号。
				log.InfoContext(ctx, "客户端已取消，停止尝试", "err", err)
				tr.add(n, lease, attemptStart, 0, KindCanceled, err.Error(), 0)
				return canceled()
			}
			var tf *upstream.Failure
			if errors.As(err, &tf) {
				// 取令牌时上游拒绝（凭据失效、账号被停用等）：按上游失败处理这个账号，换号。
				d := decide(*tf, p, time.Now())
				cooldown, _ := r.applyDecision(ctx, lease.Account, lease.Model, *tf, d, p, req.Op.Image())
				log.WarnContext(ctx, "取访问令牌失败", "status", tf.Status, "kind", tf.Kind, "reason", tf.Reason,
					"cooldown", cooldown, "disable", d.disable, "message", tf.Message)
				tr.add(n, lease, attemptStart, tf.Status, string(tf.Kind), tf.Message, cooldown)
				last = &failure{kind: tf.Kind, err: fmt.Errorf("upstream HTTP %d %s", tf.Status, tf.Kind), cooldown: cooldown}
				continue
			}
			r.pool.NoteFailure(id)
			last = &failure{err: err}
			kind := r.transportFailure(ctx, lease.Account, err)
			log.WarnContext(ctx, "上游调用失败，换号重试", "kind", kind, "err", err)
			tr.add(n, lease, attemptStart, 0, kind, err.Error(), 0)
			continue
		}
		c := &call{try: n, started: attemptStart, lease: lease, up: up, acquireDur: acquireDur}
		var ue upstream.Failure
		if up.Stream != nil {
			body, err := firstFrame(up, req.Stream)
			if err == nil {
				// 流式的首字延迟：从发出请求（选号之后）到收到第一个事件，智能选号用；非流式整段生成完才返回，不计。
				var firstByte time.Duration
				if req.Stream {
					firstByte = time.Since(attemptStart) - acquireDur
				}
				r.pool.NoteSuccess(lease.Account.ID, firstByte)
				r.bindAffinity(req, stickyKey, tr.affinity, lease.Account.ID, p.StickyTTL)
				log.DebugContext(ctx, "上游响应", "status", up.Status, "proto", up.Proto, "latency_ms", time.Since(start).Milliseconds())
				return &Response{Status: up.Status, Body: body, Header: up.ClientHeader, relay: r, cfg: cfg, req: req, requestID: logx.RequestID(ctx), trace: tr, call: c,
					clientDone: ctx.Done()}, nil
			}
			// 第一个事件发给客户端之前（非流式是读完之前）就出错：客户端什么都还没收到，可以透明地换号。错误事件按非 2xx
			// 处理（下面），断开、空闲超时、流不完整按连接失败处理。
			up.Body.Close()
			var se *upstream.StreamError
			if !errors.As(err, &se) {
				lease.Release()
				if ctx.Err() != nil {
					log.InfoContext(ctx, "客户端已取消，停止尝试", "err", err)
					tr.add(n, lease, attemptStart, 0, KindCanceled, err.Error(), 0)
					return canceled()
				}
				kind := KindStreamIdle
				if !errors.Is(err, ErrStreamIdle) {
					kind = r.transportFailure(ctx, lease.Account, err)
				}
				r.pool.NoteFailure(lease.Account.ID)
				log.WarnContext(ctx, "流式第一个事件之前读取失败，换号重试", "kind", kind, "err", err)
				tr.add(n, lease, attemptStart, up.Status, kind, err.Error(), 0)
				tr.lost = c
				last = &failure{err: err}
				continue
			}
			ue = se.Failure
		} else if req.Op.Image() && up.Status/100 == 2 {
			// 生图、改图：读完整个响应再交给客户端，读取失败（断开、超时、太大）还能换号，客户端无感。
			body, err := io.ReadAll(io.LimitReader(up.Body, imageBodyLimit+1))
			if err == nil && len(body) > imageBodyLimit {
				err = fmt.Errorf("image response exceeds %d MiB", imageBodyLimit>>20)
			}
			if err != nil {
				up.Body.Close()
				lease.Release()
				if ctx.Err() != nil {
					log.InfoContext(ctx, "客户端已取消，停止尝试", "err", err)
					tr.add(n, lease, attemptStart, 0, KindCanceled, err.Error(), 0)
					return canceled()
				}
				kind := r.transportFailure(ctx, lease.Account, err)
				r.pool.NoteFailure(lease.Account.ID)
				log.WarnContext(ctx, "读取生图结果失败，换号重试", "kind", kind, "err", err)
				tr.add(n, lease, attemptStart, up.Status, kind, err.Error(), 0)
				tr.lost = c
				last = &failure{err: err}
				continue
			}
			c.usage = upstream.ImageUsage(body)
			imageResult(tr.image, body)
			r.pool.NoteSuccess(lease.Account.ID, 0)
			r.bindAffinity(req, stickyKey, tr.affinity, lease.Account.ID, p.StickyTTL)
			log.DebugContext(ctx, "上游响应", "status", up.Status, "proto", up.Proto, "bytes", len(body),
				"latency_ms", time.Since(start).Milliseconds())
			return &Response{Status: up.Status, Body: bytes.NewReader(body), relay: r, cfg: cfg, req: req,
				requestID: logx.RequestID(ctx), trace: tr, call: c, clientDone: ctx.Done()}, nil
		} else {
			body, _ := io.ReadAll(io.LimitReader(up.Body, errorBodyLimit))
			up.Body.Close()
			ue = r.up.Classify(up.Status, up.Header, body, time.Now())
		}

		if ue.Kind == upstream.KindUnauthorized && !reauthed[lease.Account.ID] {
			// 上游拒绝了访问令牌：先强制刷新一次再重试，刷新也被拒才按凭据失效处理。
			reauthed[lease.Account.ID] = true
			rerr := r.forceToken(ctx, lease.Account)
			if rerr == nil {
				log.WarnContext(ctx, "上游拒绝了访问令牌，已刷新，同号重试", "status", ue.Status, "reason", ue.Reason)
				tr.add(n, lease, attemptStart, ue.Status, string(ue.Kind), ue.Message, 0)
				held = lease
				try--
				continue
			}
			var rf *upstream.Failure
			if errors.As(rerr, &rf) {
				ue = *rf
			}
			log.WarnContext(ctx, "上游拒绝了访问令牌，刷新失败", "err", rerr)
		}
		now := time.Now()
		d := decide(ue, p, now)
		if wait, ok := sameAccountWait(d.retrySame, ue, backoffs[lease.Account.ID], now); ok {
			// 上游暂时忙（过载、偶发 5xx）：先等一下在同一账号上再试，换号会丢掉这个账号上的缓存。不冷却、不换号。
			backoffs[lease.Account.ID]++
			log.WarnContext(ctx, "上游暂时忙，同号重试", "status", ue.Status, "kind", ue.Kind, "reason", ue.Reason,
				"wait", wait, "retry", backoffs[lease.Account.ID], "message", ue.Message)
			tr.add(n, lease, attemptStart, ue.Status, string(ue.Kind), ue.Message, 0)
			lastUpstream, lastErr = c, ue
			if !sleepCtx(ctx, wait) {
				lease.Release()
				return canceled()
			}
			held = lease
			try--
			continue
		}
		cooldown, until := r.applyDecision(ctx, lease.Account, lease.Model, ue, d, p, req.Op.Image())
		if ue.Kind == upstream.KindServerError || ue.Kind == upstream.KindRateLimit {
			r.pool.NoteFailure(lease.Account.ID) // 账号近期的失败率，智能选号用
		}
		lease.Release()
		log.WarnContext(ctx, "上游返回错误",
			"status", ue.Status, "kind", ue.Kind, "reason", ue.Reason, "type", ue.Type, "action", d.action,
			"cooldown", cooldown, "disable", d.disable, "message", ue.Message)
		tr.add(n, lease, attemptStart, ue.Status, string(ue.Kind), ue.Message, cooldown)
		if d.action == actionReturn {
			r.recordFailure(ctx, req, tr, c, ue)
			return nil, errFromUpstream(ue)
		}
		if cooldown > 0 {
			if minCooldown == 0 || cooldown < minCooldown {
				minCooldown = cooldown
			}
			if until.After(now) && (readyAt.IsZero() || until.Before(readyAt)) {
				readyAt = until
			}
		}
		// 瞬时 429（上游没给恢复时间）：换下一个账号前等一下，避免连打；只对还有下一次尝试的情况设。
		if d.backoff && try < p.MaxAttempts {
			delayNext = p.RateLimitRetryDelay
		}
		last = &failure{kind: ue.Kind, err: fmt.Errorf("upstream HTTP %d %s", ue.Status, ue.Kind), cooldown: cooldown}
		lastUpstream, lastErr = c, ue
	}
	return fail(exhaustedError(nil, last, minCooldown))
}

// sleepCtx 睡 d，被 ctx 取消时提前返回 false，正常睡满返回 true。d <= 0 直接返回 true。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// minCooldownWait 是等冷却的最短时长：冷却刚好到期时也等这么一下，保证等待时间一定会用完，不会原地打转。
const minCooldownWait = 100 * time.Millisecond

// waitCooldown 在选不到账号时决定要不要等冷却：最早恢复的时间（号池给的，和这一轮里试过的账号冷却结束的 readyAt
// 取较早的）在剩余的等待时间 left 内时，等到那时、记进 tr，返回 true，调用方清空试过的账号再选一轮。
// 没有在冷却的账号、等不及或等待期间客户端取消时返回 false。
func waitCooldown(ctx context.Context, err error, readyAt time.Time, left *time.Duration, tr *trace, model string) bool {
	if *left <= 0 || errors.Is(err, ErrModelNotFound) {
		return false
	}
	at := readyAt
	var ue *pool.UnavailableError
	if errors.As(err, &ue) && !ue.RetryAt.IsZero() && (at.IsZero() || ue.RetryAt.Before(at)) {
		at = ue.RetryAt
	}
	if at.IsZero() {
		return false
	}
	d := max(time.Until(at), minCooldownWait)
	if d > *left {
		return false
	}
	slog.InfoContext(ctx, "账号都在冷却，等最早恢复的再试", "model", model, "wait", d)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	*left -= d
	tr.cooldownWait += d
	return true
}

// firstFrame 先从上游的事件流里读出一部分再交给客户端，之前的错误（错误事件、连接断开、空闲超时）还能换号重试，
// 客户端无感：流式读出第一个事件（response.created），返回从它开始的响应体；非流式读完整个事件流，返回最终的
// 响应对象（JSON）。
func firstFrame(up *upstream.Call, stream bool) (io.Reader, error) {
	if !stream {
		final, err := upstream.Collect(up.Stream)
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(final), nil
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := up.Body.Read(buf)
		switch {
		case n > 0:
			return io.MultiReader(bytes.NewReader(buf[:n]), up.Body), nil
		case errors.Is(err, io.EOF):
			return up.Body, nil
		case err != nil:
			return nil, err
		}
	}
}

// applyDecision 执行决定里对账号的处理：冷却（额度耗尽时和它共用额度的模型一起冷却）或停用。image 为真时是生图、
// 改图的失败：生图的限额和账号的额度窗口是两回事（生图响应头报的是生图自己的限额，未实抓核对），额度耗尽只冷却这个
// 生图模型，上游没给恢复时间时按默认时长，不按额度窗口的重置时间。
// 返回实际施加的冷却时长和截止时间（没冷却时为零值）。
func (r *Relay) applyDecision(ctx context.Context, account *pool.Account, model string, ue upstream.Failure, d decision, p Policy, image bool) (time.Duration, time.Time) {
	id := account.ID
	if d.disable != "" {
		r.disableAccount(ctx, id, d.disable)
		return 0, time.Time{}
	}
	cooldown := d.cooldown
	if d.backoff {
		cooldown = rateLimitBackoff(r.pool.NoteRateLimit(id), p)
	}
	if ue.Kind == upstream.KindQuotaExhausted && !image {
		r.recheckCredits(ctx, account)
	}
	if ue.Kind == upstream.KindQuotaExhausted && ue.ResetAt.IsZero() && !image {
		// 上游没给恢复时间：冷却到这个模型额度窗口的重置时间（额度快照里有时），刷新额度时发现恢复了会提前解除。
		if reset := account.QuotaReset(model); reset.After(time.Now()) {
			cooldown = untilReset(reset, time.Now())
		}
	}
	var until time.Time
	if cooldown > 0 {
		models := []string{model}
		if !image {
			models = cooledModels(account, model, ue.Kind)
		}
		until = time.Now().Add(cooldown)
		r.pool.Cooldown(ctx, id, until, string(ue.Kind), models...)
	}
	return cooldown, until
}

// cooledModels 返回一次冷却要冷却的模型：出错的模型；额度耗尽时再加上和它共用额度的模型（见 pool.Account.QuotaPeers），
// 不再挨个撞 429，额度恢复后由 ReconcileCooldowns 一起解除。出错的模型在最前。
func cooledModels(account *pool.Account, model string, kind upstream.Kind) []string {
	if kind == upstream.KindQuotaExhausted {
		return account.QuotaPeers(model)
	}
	return []string{model}
}

// disableAccount 自动停用账号并记下原因，刷新号池，发出告警事件；账号被停用（封禁）时按设置暂停号池。
// 不随请求取消。账号已经因同一原因停用（如检测被停用的账号是否恢复，结果仍是停用）时什么都不做：不重复告警，
// 也不再暂停号池。
func (r *Relay) disableAccount(ctx context.Context, id int64, reason string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changed, err := r.store.DisableAccount(ctx, id, reason)
	if err != nil {
		slog.ErrorContext(ctx, "自动停用账号失败", "account_id", id, "reason", reason, "err", err)
		return
	}
	if !changed {
		slog.InfoContext(ctx, "账号已因同一原因停用，不重复处理", "account_id", id, "reason", reason)
		return
	}
	slog.WarnContext(ctx, "已自动停用账号", "account_id", id, "reason", reason)
	if err := r.pool.Reload(ctx); err != nil {
		slog.ErrorContext(ctx, "刷新号池失败", "err", err)
	}
	switch reason {
	case ReasonSuspended:
		r.emit(Event{Type: EventAccountBanned, AccountID: id})
		r.pauseAfterBan(ctx, id)
	case ReasonUnauthorized:
		r.emit(Event{Type: EventTokenInvalid, AccountID: id})
	}
}

// disableRefused 在后台刷新账号被上游明确拒绝（凭据失效、账号被停用，判断同生成请求，见 decide）时马上停用账号并告警，
// 不等下一个请求撞上；连不上、限流、上游出错不停用。a 可能是几分钟前的快照：账号已经停用、删除或换了凭据的（不在号池里，
// 或和号池里的凭据不同）不动，免得误停刚重新授权的账号，真失效的下次刷新还会发现。
func (r *Relay) disableRefused(ctx context.Context, a *store.Account, err error) {
	var f *upstream.Failure
	if !errors.As(err, &f) {
		return
	}
	reason := decide(*f, r.Policy(), time.Now()).disable
	if reason == "" {
		return
	}
	if slices.ContainsFunc(r.pool.Accounts(), func(c *pool.Account) bool { return c.ID == a.ID && c.Credential == a.Credential }) {
		r.disableAccount(ctx, a.ID, reason)
	}
}

// noteNoAccount 在选不到账号时发出没号可用的事件：支持该模型的账号都在冷却、暂停或已停用（只是并发满、
// 等不到名额的不算，那是容量问题）。readyAt 是这次请求试过的账号冷却最早结束的时间（号池给的恢复时间不含它们），
// 和号池的取较早的作为最早恢复时间。groups 是请求的 Key 限定的分组（不限时为空），告警里说明是哪些分组没号。
func (r *Relay) noteNoAccount(model string, groups []int64, err error, readyAt time.Time) {
	retryAt := readyAt
	var ue *pool.UnavailableError
	if errors.As(err, &ue) {
		if ue.Busy {
			return
		}
		if !ue.RetryAt.IsZero() && (retryAt.IsZero() || ue.RetryAt.Before(retryAt)) {
			retryAt = ue.RetryAt
		}
	}
	r.emit(Event{Type: EventNoAccount, Model: model, RetryAt: retryAt, Groups: groups})
}

// transportFailure 处理没拿到上游响应的失败，返回尝试记录里的分类：代理连不上时暂停这个账号一会儿
// （换号也许能走别的代理），发出事件，记 KindProxy；其余记 KindTransport。生成请求没发到上游、还能同号重试时不走这里
// （见 Policy.ConnectRetries）。
func (r *Relay) transportFailure(ctx context.Context, a *pool.Account, err error) string {
	if !outbound.IsProxyError(err) {
		return KindTransport
	}
	r.pool.Pause(a.ID, time.Now().Add(proxyPause))
	slog.WarnContext(ctx, "账号的代理连不上，暂停调度", "account_id", a.ID, "pause", proxyPause)
	r.noteProxyError(a)
	return KindProxy
}

// noteProxyError 在请求连不上账号绑定的代理时发出事件，服务层据此马上测试这个代理。没绑代理的（走全局代理）没有可测的。
func (r *Relay) noteProxyError(a *pool.Account) {
	if a.ProxyID != 0 {
		r.emit(Event{Type: EventProxyUnreachable, AccountID: a.ID, ProxyID: a.ProxyID})
	}
}

// callAccount 用选中的账号调用上游一次（经账号的出口取令牌、发请求），返回上游响应。
func (r *Relay) callAccount(ctx context.Context, cfg *runtimeConfig, lease *pool.Lease, req Request) (*upstream.Call, error) {
	account := lease.Account
	acc := account.Upstream()
	rt, err := r.Route(account.ProxyURL, acc)
	if err != nil {
		return nil, err
	}
	// 时间限制见 stream.go。流式响应需要在读取期间保持 ctx，故不能在此 defer cancel；交由 body 关闭时回收。
	callCtx, cancel, headerArrived, headerTimedOut := startCall(ctx, req.Stream)
	tok, err := r.token(callCtx, rt.Control, acc, false)
	if err != nil {
		cancel()
		return nil, err
	}
	var up *upstream.Call
	if req.Op.Image() {
		im, ok := r.up.(upstream.Imager)
		if !ok {
			cancel()
			return nil, errors.New("upstream cannot generate images")
		}
		up, err = im.SendImage(callCtx, rt.Data, acc, tok, &upstream.Request{Op: req.Op, Model: lease.Model, Body: req.Body,
			Header: req.Header, Conversation: req.conversation(), WebSocket: cfg.policy.UpstreamWebSocket,
			StripWorkspaceGit: cfg.policy.StripWorkspaceGit, Route: rt})
	} else {
		var native json.RawMessage
		if m, ok := account.Model(lease.Model); ok {
			native = m.Native
		}
		up, err = r.up.Send(callCtx, rt.Data, acc, tok, &upstream.Request{Model: lease.Model, Body: req.Body, Native: native, Header: req.Header,
			Conversation: req.conversation(), WebSocket: cfg.policy.UpstreamWebSocket,
			WebSocketWait: cfg.policy.UpstreamWebSocketWait, WebSocketIdle: cfg.policy.UpstreamWebSocketIdle,
			ClientWebSocket: req.ClientWebSocket, Route: rt,
			Timezone: requestTimezone(cfg.policy, account.Account), StripWorkspaceGit: cfg.policy.StripWorkspaceGit,
			RepairReasoning: cfg.policy.RepairReasoning})
	}
	headerArrived()
	if err != nil {
		cancel()
		if headerTimedOut() {
			err = errHeaderTimeout
		}
		return nil, err
	}
	// 生图的响应头里的额度可能是另一组限制（未在真实账号上核对），不拿它更新额度；生图也不报模型目录的版本。
	if !req.Op.Image() {
		up.Credits = r.noteQuotaHeader(ctx, account, up.Header) && up.Status/100 == 2
		r.noteModelsTag(account, up.ModelsTag)
		if up.Status/100 == 2 {
			r.noteServedModel(ctx, cfg.policy, account, lease.Model, up.ServedModel)
		}
	}
	switch {
	case up.Stream != nil && req.Stream:
		up.Body = watchIdle(up.Stream, up.Stream.LastRead, cfg.policy.StreamIdleTimeout, cancel)
	default:
		up.Body = withCancel(up.Body, cancel)
	}
	return up, nil
}

// userAgentLimit 是记进用量的 User-Agent 最大长度。
const userAgentLimit = 512

// usageRecord 生成一条用量记录的公共部分：c 是最终那次尝试。
func usageRecord(requestID string, req Request, tr *trace, c *call) *store.UsageRecord {
	now := time.Now()
	return &store.UsageRecord{
		RequestID:     requestID,
		APIKeyID:      req.APIKeyID,
		AccountID:     c.lease.Account.ID,
		RequestModel:  req.requestModel(),
		ResolvedModel: c.lease.Model,
		UpstreamModel: c.up.ServedModel,
		Protocol:      req.Protocol,
		Reasoning:     req.Reasoning,
		ServiceTier:   req.ServiceTier,
		StatusCode:    c.up.Status,
		Stream:        req.Stream,
		LatencyMs:     now.Sub(tr.start).Milliseconds(),
		CreatedAt:     now.UnixMilli(),
		ClientIP:      req.ClientIP,
		UserAgent:     clientUA(req.UserAgent),
		Credits:       c.up.Credits,
	}
}

// recordUsage 在成功响应关闭时生成用量记录，交给写协程异步落库，避开请求热路径。
// 成功的那次尝试在这里才记进尝试列表：耗时要算到流读完。
//
// 流式中途出错时客户端收到的是 200 加一个错误事件，用量记成失败：空闲断开记 504；上游推来错误事件记它的状态码，
// 并且和非 2xx 一样处理账号（冷却、停用）；上游连接中途断开或流不完整记 502。
// 客户端在输出中途断开时记 499：上游请求随之取消，没收到用量。
func (r *Relay) recordUsage(resp *Response) {
	c, up := resp.call, resp.call.up
	rec := usageRecord(resp.requestID, resp.req, resp.trace, c)
	st := up.Stream
	var usage *upstream.Usage
	if st == nil {
		// 生图、改图：响应已经读完（见 generate），用量是读完时取的。
		usage = c.usage
	} else {
		usage = st.Usage()
	}
	var uerr *store.UsageError
	switch {
	case st == nil:
		resp.trace.add(c.try, c.lease, c.started, up.Status, "success", "", 0)
	case streamIdled(up.Body):
		uerr = &store.UsageError{Kind: KindStreamIdle,
			Message: fmt.Sprintf("upstream stream idle timeout: no data for %s, disconnected", resp.cfg.policy.StreamIdleTimeout)}
		rec.StatusCode = http.StatusGatewayTimeout
		resp.trace.add(c.try, c.lease, c.started, up.Status, KindStreamIdle, uerr.Message, 0)
	case st.Failure() != nil:
		se := st.Failure()
		cooldown := r.midStreamError(resp, se.Failure)
		uerr = &store.UsageError{Kind: string(se.Kind), Reason: se.Reason, Message: se.Message}
		rec.StatusCode = se.Status
		resp.trace.add(c.try, c.lease, c.started, se.Status, string(se.Kind), se.Message, cooldown)
	case usage != nil:
		resp.trace.add(c.try, c.lease, c.started, up.Status, "success", "", 0)
	case resp.clientGone() || st.ReadErr() == nil:
		// 没读完：请求的 ctx 取消了，或者读上游没出错却停了（转发给客户端失败），都是客户端断开。
		uerr = &store.UsageError{Kind: KindCanceled, Message: "客户端在输出中途断开"}
		rec.StatusCode = StatusClientClosed
		resp.trace.add(c.try, c.lease, c.started, up.Status, KindCanceled, uerr.Message, 0)
	default:
		err := st.ReadErr()
		uerr = &store.UsageError{Kind: KindTransport, Message: "upstream connection lost mid-stream: " + err.Error()}
		rec.StatusCode = http.StatusBadGateway
		resp.trace.add(c.try, c.lease, c.started, up.Status, KindTransport, uerr.Message, 0)
		slog.WarnContext(logx.WithRequestID(context.Background(), resp.requestID), "上游在流式中途断开",
			"account_id", c.lease.Account.ID, "model", c.lease.Model, "err", err)
	}
	if usage != nil {
		fillUsage(rec, usage)
		resp.trace.stopReason, resp.trace.upstreamStop = usage.Status, usage.IncompleteReason
		resp.trace.reasoningRemoved = usage.ReasoningRemoved
		if len(usage.ReasoningRemoved) > 0 {
			// 上游删了推理：记结构摘要（按条目类型、增量续接实际发了什么），排查推理为什么没用上。
			resp.trace.request = requestSummary(resp.req.Body, up)
		}
		args := []any{"model", c.lease.Model, "input", usage.InputTokens, "cached", usage.CachedTokens}
		if usage.CacheWriteTokens != nil {
			args = append(args, "cache_write", *usage.CacheWriteTokens)
		}
		if usage.CacheWriteLongTokens != nil {
			args = append(args, "cache_write_long", *usage.CacheWriteLongTokens)
		}
		if usage.ImageTokens > 0 {
			args = append(args, "image", usage.ImageTokens)
		}
		args = append(args, "output", usage.OutputTokens, "reasoning", usage.ReasoningTokens)
		if usage.WebSearchCalls > 0 {
			args = append(args, "web_search", usage.WebSearchCalls)
		}
		slog.DebugContext(logx.WithRequestID(context.Background(), resp.requestID), "上游计量", args...)
	}
	cost := r.cost(rec)
	if cost != nil {
		rec.CostNanos = &cost.Nanos
	}
	// 首字是从网关收到请求到上游开始响应（HTTP 的响应头、WebSocket 的第一个事件），流式、非流式都记，不含模型思考
	// 和生成；第一个输出（含思考的等待）在详情的时间线里（timings.first_text_ms）。
	rec.FirstTokenMs = offset(resp.trace.start, up.HeaderAt)
	rec.Detail = resp.trace.detail(c, uerr, cost)
	r.enqueueUsage(rec)
}

// fillUsage 把上游用量写进用量记录：输入含读缓存和写缓存；Responses 的输出含思考，记录里的输出按库里的口径去掉思考
// （思考另记，见 store.UsageRecord），合计不变。写缓存（和其中长留存的部分）上游报了才记，没报时留空。
func fillUsage(rec *store.UsageRecord, u *upstream.Usage) {
	thoughts := min(u.ReasoningTokens, u.OutputTokens)
	rec.PromptTokens = u.InputTokens
	rec.OutputTokens = u.OutputTokens - thoughts
	rec.TotalTokens = u.InputTokens + u.OutputTokens
	cached := u.CachedTokens
	rec.CachedTokens, rec.ThoughtsTokens = &cached, &thoughts
	if u.CacheWriteTokens != nil {
		write := *u.CacheWriteTokens
		rec.CacheWriteTokens = &write
	}
	if u.CacheWriteLongTokens != nil {
		long := *u.CacheWriteLongTokens
		rec.CacheWriteLongTokens = &long
	}
	rec.WebSearchCalls = u.WebSearchCalls
	rec.ImageTokens = u.ImageTokens
}

// serviceTierLimit 是记进用量的服务档位的最大长度，更长的不记。
const serviceTierLimit = 32

// NormalizeServiceTier 整理请求里的服务档位（Responses 的 service_tier）：去掉首尾空白、转小写；太长或带控制字符的
// 当作没写。
func NormalizeServiceTier(tier string) string {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if len(tier) > serviceTierLimit || strings.ContainsFunc(tier, unicode.IsControl) {
		return ""
	}
	return tier
}

// midStreamError 处理上游在流式中途推来的错误帧：和非 2xx 一样冷却或停用账号。这次请求已经开始输出，不再换号。
// 返回施加的冷却时长。在响应关闭时调用，请求的 ctx 可能已经取消，日志另带请求 ID。
func (r *Relay) midStreamError(resp *Response, ue upstream.Failure) time.Duration {
	ctx := logx.WithRequestID(context.Background(), resp.requestID)
	lease, p := resp.call.lease, resp.cfg.policy
	d := decide(ue, p, time.Now())
	cooldown, _ := r.applyDecision(ctx, lease.Account, lease.Model, ue, d, p, resp.req.Op.Image())
	slog.WarnContext(ctx, "上游在流式中途返回错误",
		"account_id", lease.Account.ID, "model", lease.Model,
		"status", ue.Status, "kind", ue.Kind, "reason", ue.Reason, "cooldown", cooldown, "disable", d.disable, "message", ue.Message)
	return cooldown
}

// recordFailure 为最终失败的请求记一条用量：c 是决定了结果的那次尝试（没有 token），状态码记分类时用的上游状态码
// （2xx 里带错误的按错误的状态码），详情里带上全部尝试和失败原因。换号重试中途的失败只进尝试列表，不单独记。
func (r *Relay) recordFailure(ctx context.Context, req Request, tr *trace, c *call, ue upstream.Failure) {
	requestID := logx.RequestID(ctx)
	rec := usageRecord(requestID, req, tr, c)
	rec.StatusCode = ue.Status
	// 上游拒绝的请求：记结构摘要（默认）和上游错误原文，开了"保存失败请求的正文"时把发出的请求体交给后台保存。
	tr.request = requestSummary(req.Body, c.up)
	tr.requestBody = r.capture.offer(requestID, c.up.Sent, time.Now())
	rec.Detail = tr.detail(c, &store.UsageError{Kind: string(ue.Kind), Reason: ue.Reason, Message: ue.Message, Raw: ue.Raw}, nil)
	r.enqueueUsage(rec)
}

// cost 按记录时的价格算费用（实际发给上游的模型、请求的服务档位）；没有价格服务、没有 token 或没有价格时返回 nil，之后有了价格再补算。
func (r *Relay) cost(rec *store.UsageRecord) *store.UsageCost {
	if r.prices == nil {
		return nil
	}
	u := pricing.Usage{Prompt: rec.PromptTokens, Output: rec.OutputTokens, Image: rec.ImageTokens, WebSearches: rec.WebSearchCalls}
	if rec.CachedTokens != nil {
		u.Cached = *rec.CachedTokens
	}
	if rec.CacheWriteTokens != nil {
		u.CacheWrite = *rec.CacheWriteTokens
	}
	if rec.CacheWriteLongTokens != nil {
		u.CacheWriteLong = *rec.CacheWriteLongTokens
	}
	if rec.ThoughtsTokens != nil {
		u.Thoughts = *rec.ThoughtsTokens
	}
	return r.prices.Cost(rec.ResolvedModel, rec.ServiceTier, u)
}

// enqueueUsage 调用用量回调后把记录交给写协程。
func (r *Relay) enqueueUsage(rec *store.UsageRecord) {
	if r.onUsage != nil {
		r.onUsage(rec)
	}
	r.usage.Enqueue(rec)
}
