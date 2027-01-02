// Package server 组装 HTTP 路由、鉴权中间件、入站接口与管理端接口。
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shiceai/codex2api/internal/config"
	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upgrade"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Service 持有各依赖，供 handler 使用。
type Service struct {
	cfg    config.Config
	store  *store.Store
	enc    *cryptox.Cipher
	relay  *relay.Relay
	prices *pricing.Service
	keys   *apiKeyCache
	// wsIn 是入站的 Responses WebSocket 连接（见 openai_responses_ws.go）。
	wsIn wsHub
	// pingURL 是代理测试测延迟用的上游地址（见 upstream.Pinger），适配没给时为空，只测出口。
	pingURL string
	// versions 查官方客户端的最新版本（见 upstream.VersionChecker），适配没实现时为 nil，也没有这个后台任务。
	versions upstream.VersionChecker
	// profiles 是上游适配可选的客户端画像（见 upstream.ClientProfiler），适配没实现时为 nil（管理端隐藏该设置）。
	profiles upstream.ClientProfiler
	// trusted 是可信反代，adminAllow 是管理端白名单（空为不限），启动时从配置解析（见 clientip.go）。
	trusted    []netip.Prefix
	adminAllow []netip.Prefix
	// guard 记各地址的错误管理口令，太多时锁定（见 adminguard.go）。
	guard *adminGuard
	// oauth 是登录添加账号的授权会话（见 oauth.go），零值可用。
	oauth oauthSessions
	// importProxyMu 让导入时添加账号指定的代理（见 import.go 的 importProxy）一次只有一个，同一地址不会加两个。
	importProxyMu sync.Mutex
	// build 是版本信息，启动时读一次（见 session.go）。
	build buildInfo
	// upgrade 查新版本、执行在线升级（见 system.go）。
	upgrade *upgrade.Manager
	// notifier 把账号被封、Key 失效、没号可用等事件发到管理端配置的通知渠道（见 notify.go）。
	notifier *notify.Dispatcher
	// quotaAlertMu 让额度告警的检查（见 quotaalert.go）一次只跑一个，免得同一档发两次。
	quotaAlertMu sync.Mutex
	// planAlertMu 让订阅快到期的检查（见 planalert.go）一次只跑一个，免得同一次到期发两次。
	planAlertMu sync.Mutex
	// replay 记下 Chat、Anthropic 回复的上游原始输出，下一轮换回去（见 replay.go）。
	replay *replayCache
	// aliases 是生效的模型别名规则（见 modelalias.go），零值可用。
	aliases modelAliases
	// hidden 是对外模型列表里隐藏的模型（见 modellist.go），零值可用。
	hidden hiddenModels
	// listAliases 为真时不带 * 的自定义别名也列进对外模型列表（见 modellist.go 的 aliasModels），默认关。
	listAliases atomic.Bool
	// bgStop、bg 控制服务自己的后台任务：代理定时测试（egress.go）、代理流量落库（proxy_traffic.go）、用量记录清理（retention.go）。
	bgStop   chan struct{}
	retests  proxyRetests // 请求连不上代理时的测试限频
	bg       sync.WaitGroup
	stopOnce sync.Once
	// trafficIDs 是代理流量落库时地址到代理 ID 的对照（见 proxy_traffic.go）。
	trafficIDs trafficIDs
	// purging 表示正在清理用量记录（后台和手动不同时跑）。
	purging atomic.Bool
	// tasks 记各后台任务的运行情况，sampler 定时采样进程和主机指标，usageCount 缓存用量记录条数（运维页，见 ops.go）。
	tasks      *ops.Tasks
	sampler    *ops.Sampler
	usageCount usageCountCache
	startedAt  time.Time
}

// NewService 构造服务，up 是上游适配。从库加载号池、API Key 缓存、价格和设置，启动后台额度刷新、价格同步、
// 代理出口检测、新版本检查、官方版本检查和运维页的指标采样。
// 用完调用 Close。
func NewService(ctx context.Context, cfg config.Config, st *store.Store, enc *cryptox.Cipher, up upstream.Upstream) (*Service, error) {
	trusted, err := parsePrefixes(cfg.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("CODEX2API_TRUSTED_PROXIES: %w", err)
	}
	adminAllow, err := parsePrefixes(cfg.AdminAllow)
	if err != nil {
		return nil, fmt.Errorf("CODEX2API_ADMIN_ALLOW: %w", err)
	}
	if len(adminAllow) > 0 {
		slog.Info("管理端只允许这些地址访问", "allow", adminAllow)
	}
	// svc 在下面构造；新版本回调最早在启动一分钟后由后台检查调用，那时已赋值。
	var svc *Service
	upg, err := upgrade.New(upgrade.Options{
		DataDir: cfg.DataDir,
		Version: readBuildInfo(cfg.Version).Version,
		Enabled: cfg.Update,
		API:     cfg.UpdateAPI,
		Backup:  st.BackupTo,
		OnNewVersion: func(rel upgrade.Release) {
			if svc != nil {
				svc.notifyNewVersion(rel)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	svc = &Service{
		cfg:      cfg,
		store:    st,
		enc:      enc,
		relay:    relay.New(up, outbound.NewRoutes(), st, enc),
		prices:   pricing.New(st),
		keys:     newAPIKeyCache(st),
		build:    readBuildInfo(cfg.Version),
		upgrade:  upg,
		notifier: notify.New(st, enc),
		replay:   newReplayCache(),

		trusted:    trusted,
		adminAllow: adminAllow,
		guard:      newAdminGuard(),

		bgStop: make(chan struct{}),
		tasks:  ops.NewTasks(),
	}
	if p, ok := up.(upstream.Pinger); ok {
		svc.pingURL = p.PingURL()
	}
	svc.versions, _ = up.(upstream.VersionChecker)
	svc.profiles, _ = up.(upstream.ClientProfiler)
	for _, name := range taskOrder {
		if (name == taskHubVersion && svc.versions == nil) || (name == taskResetCredit && !svc.relay.SupportsResetCredits()) {
			continue
		}
		svc.tasks.Add(name)
	}
	// 每条用量记录累加到对应 Key 本周期的 Token 用量上（Token 上限用）。
	svc.relay.SetUsageHook(func(rec *store.UsageRecord) { svc.keys.AddTokens(rec.APIKeyID, rec.TotalTokens) })
	// 用量记录按记录时的模型价格算费用。
	svc.relay.SetPricing(svc.prices)
	// 账号被封、Key 失效、没号可用、号池暂停等发告警通知。
	svc.relay.SetEventHandler(svc.onRelayEvent)
	if err := svc.prices.Load(ctx); err != nil {
		return nil, err
	}
	if err := svc.relay.Reload(ctx); err != nil {
		return nil, err
	}
	if err := svc.relay.LoadCooldowns(ctx); err != nil {
		return nil, err
	}
	if err := svc.relay.LoadPoolPause(ctx); err != nil {
		return nil, err
	}
	if err := svc.keys.Reload(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadScheduling(ctx); err != nil {
		return nil, err
	}
	svc.loadClientProfileDefault(ctx)
	if err := svc.loadWarmup(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadRequestCapture(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadMetering(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadModelAliases(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadModelList(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadNotify(ctx); err != nil {
		return nil, err
	}
	svc.startOps(ctx)
	svc.relay.StartQuotaRefresh(svc.tasks.Get(taskQuotaRefresh))
	svc.relay.StartWindowOpen(svc.tasks.Get(taskWindowOpen))
	if svc.relay.SupportsResetCredits() {
		svc.relay.StartResetAuto(svc.tasks.Get(taskResetCredit))
	}
	if cfg.PriceSync {
		svc.prices.Start()
	}
	svc.startEgressChecks()
	svc.startTrafficFlush()
	svc.startPlanAlerts()
	svc.startUsagePurge()
	svc.startHubVersionCheck()
	svc.upgrade.Start()
	return svc, nil
}

// Close 释放服务持有的后台资源：停止后台额度刷新、价格同步、代理测试、用量清理、新版本检查、官方版本检查，写完代理流量，
// 等密钥最近使用时间写完，写完排队的用量记录。
// 应在 HTTP 服务停止后调用。
func (s *Service) Close(ctx context.Context) error {
	s.stopOnce.Do(func() { close(s.bgStop) })
	s.upgrade.Close()
	done := make(chan struct{})
	go func() {
		s.bg.Wait()
		s.keys.touches.Wait() // 请求都结束后不会再有新的，等已发出的写完
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if err := s.prices.Close(ctx); err != nil {
		slog.ErrorContext(ctx, "停止价格同步超时", "err", err)
	}
	err := s.relay.Close(ctx)
	if nerr := s.notifier.Close(ctx); nerr != nil {
		slog.ErrorContext(ctx, "等通知发完超时", "err", nerr)
	}
	return err
}

// reloadAccounts 在账号变更落库后刷新号池快照。
func (s *Service) reloadAccounts(ctx context.Context) {
	reloadSnapshot(ctx, "号池", s.relay.Reload)
	// 账号的增删、启停、同步都会改变号池合计的额度和订阅到期时间，顺带检查额度告警和订阅快到期（读一次设置，很快）。
	s.checkAccountAlerts(context.WithoutCancel(ctx))
}

// reloadKeys 在 API Key 变更落库后刷新鉴权缓存。
func (s *Service) reloadKeys(ctx context.Context) {
	reloadSnapshot(ctx, "API Key 缓存", s.keys.Reload)
}

// reloadSnapshot 刷新一份内存快照。不随请求取消：库已写入，快照必须跟上，
// 否则会按过期状态选号或鉴权。
func reloadSnapshot(ctx context.Context, name string, reload func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := reload(ctx); err != nil {
		slog.ErrorContext(ctx, "刷新"+name+"失败", "err", err)
	}
}

// syncAccount 向上游同步一个账号（邮箱、套餐、模型目录、额度，见 relay.SyncAccount），回写后刷新号池。
// 请求经账号绑定的代理出网。
func (s *Service) syncAccount(ctx context.Context, a *store.Account) error {
	if _, err := s.relay.SyncAccount(ctx, a); err != nil {
		return err
	}
	s.reloadAccounts(ctx)
	return nil
}
