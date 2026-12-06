// Package server 组装 HTTP 路由、鉴权中间件、Anthropic Messages 入站与管理端接口。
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
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upgrade"
)

// Service 持有各依赖，供 handler 使用。
type Service struct {
	cfg    config.Config
	store  *store.Store
	enc    *cryptox.Cipher
	client *kiro.Client
	relay  *relay.Relay
	prices *pricing.Service
	keys   *apiKeyCache
	// trusted 是可信反代，adminAllow 是管理端白名单（空为不限），启动时从配置解析（见 clientip.go）。
	trusted    []netip.Prefix
	adminAllow []netip.Prefix
	// guard 记各地址的错误管理口令，太多时锁定（见 adminguard.go）。
	guard *adminGuard
	// build 是版本信息，启动时读一次（见 session.go）。
	build buildInfo
	// upgrade 查新版本、执行在线升级（见 system.go）。
	upgrade *upgrade.Manager
	// notifier 把账号被封、Key 失效、没号可用等事件发到管理端配置的通知渠道（见 notify.go）。
	notifier *notify.Dispatcher
	// quotaAlertMu 让额度告警的检查（见 quotaalert.go）一次只跑一个，免得同一档发两次。
	quotaAlertMu sync.Mutex
	// aliases 是生效的模型别名规则（见 modelalias.go），零值可用。
	aliases modelAliases
	// hidden 是对外模型列表里隐藏的模型（见 modellist.go），零值可用。
	hidden hiddenModels
	// listAliases 为真时不带 * 的自定义别名也列进对外模型列表（见 modellist.go 的 aliasModels），默认关。
	listAliases atomic.Bool
	// kiroVersion 记最近一次取到官方 Kiro 版本号的时间（见 kiroversion.go）。
	kiroVersion kiroVersionState
	// bgStop、bg 控制服务自己的后台任务：代理定时测试（egress.go）、用量记录清理（retention.go）、Kiro 版本号（kiroversion.go）。
	bgStop   chan struct{}
	bg       sync.WaitGroup
	stopOnce sync.Once
	// purging 表示正在清理用量记录（后台和手动不同时跑）。
	purging atomic.Bool
	// tasks 记各后台任务的运行情况，sampler 定时采样进程和主机指标，usageCount 缓存用量记录条数（运维页，见 ops.go）。
	tasks      *ops.Tasks
	sampler    *ops.Sampler
	usageCount usageCountCache
	startedAt  time.Time
}

// NewService 构造服务，从库加载号池、API Key 缓存、价格和设置，启动后台额度刷新、价格同步、代理出口检测、新版本检查
// 和运维页的指标采样。
// 用完调用 Close。
func NewService(ctx context.Context, cfg config.Config, st *store.Store, enc *cryptox.Cipher) (*Service, error) {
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
	up, err := upgrade.New(upgrade.Options{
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
	client := kiro.NewClient(kiro.Options{
		RuntimeBase:    cfg.RuntimeBase,
		ManagementBase: cfg.ManagementBase,
		VersionURL:     cfg.VersionURL,
	})
	svc = &Service{
		cfg:      cfg,
		store:    st,
		enc:      enc,
		client:   client,
		relay:    relay.New(client, st, enc),
		prices:   pricing.New(st),
		keys:     newAPIKeyCache(st),
		build:    readBuildInfo(cfg.Version),
		upgrade:  up,
		notifier: notify.New(st, enc),

		trusted:    trusted,
		adminAllow: adminAllow,
		guard:      newAdminGuard(),

		bgStop: make(chan struct{}),
		tasks:  ops.NewTasks(),
	}
	for _, name := range taskOrder {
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
	if err := svc.loadThinking(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadRequestHandling(ctx); err != nil {
		return nil, err
	}
	if err := svc.loadNotify(ctx); err != nil {
		return nil, err
	}
	svc.startOps(ctx)
	if cfg.VersionCheck {
		// 先取一次官方最新版本号再开始服务，取不到用内置的（后台会再取）。
		vctx, cancel := context.WithTimeout(ctx, kiroVersionFetchTimeout)
		if v, err := svc.relay.RefreshVersion(vctx); err != nil {
			slog.Warn("启动时取 Kiro 最新版本号失败，先用内置版本号", "version", client.Version(), "err", err)
		} else {
			svc.kiroVersion.checkedAt = time.Now()
			slog.Info("Kiro 版本号", "version", v)
		}
		cancel()
	}
	svc.relay.StartQuotaRefresh(svc.tasks.Get(taskQuotaRefresh))
	if cfg.PriceSync {
		svc.prices.Start()
	}
	svc.startEgressChecks()
	svc.startUsagePurge()
	svc.startKiroVersionCheck()
	svc.upgrade.Start()
	return svc, nil
}

// Close 释放服务持有的后台资源：停止后台额度刷新、价格同步、代理测试、用量清理、版本检查，等密钥最近使用时间写完，
// 写完排队的用量记录。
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
	s.savePromptCache(ctx)
	if nerr := s.notifier.Close(ctx); nerr != nil {
		slog.ErrorContext(ctx, "等通知发完超时", "err", nerr)
	}
	return err
}

// reloadAccounts 在账号变更落库后刷新号池快照。
func (s *Service) reloadAccounts(ctx context.Context) {
	reloadSnapshot(ctx, "号池", s.relay.Reload)
	// 账号的增删、启停、同步都会改变号池合计的额度，顺带检查额度告警（读一次设置，很快）。
	s.checkQuotaAlerts(context.WithoutCancel(ctx))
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

// fetchAccountInfo 查账号的额度（订阅、credit、邮箱，确认能用的区域）和模型目录，填进 a（不落库）。
// 目录为空时保留旧目录（空目录会让账号变成"放行任何模型"）。请求经账号绑定的代理（a.ProxyURL）出网。
func (s *Service) fetchAccountInfo(ctx context.Context, a *store.Account) error {
	cred := kiro.Credential{APIKey: a.APIKey, MachineID: a.MachineID, Region: a.Region}
	u, err := s.client.UsageLimits(ctx, a.ProxyURL, cred)
	if err != nil {
		return err
	}
	if u.Region != "" {
		a.Region, cred.Region = u.Region, u.Region
	}
	models, err := s.client.ListModels(ctx, a.ProxyURL, cred)
	if err != nil {
		return err
	}
	if email := u.Email(); email != "" {
		a.Email = email
	}
	if len(models) > 0 {
		a.ModelsJSON = kiro.MarshalModels(models)
	}
	a.SubscriptionJSON = kiro.MarshalUsageLimits(u)
	a.SyncedAt = time.Now().UnixMilli()
	return nil
}

// syncAccount 同步一个账号（见 fetchAccountInfo），回写后刷新号池。
func (s *Service) syncAccount(ctx context.Context, a *store.Account) error {
	if err := s.fetchAccountInfo(ctx, a); err != nil {
		return err
	}
	if err := s.store.UpdateAccountSync(ctx, a); err != nil {
		return err
	}
	s.reloadAccounts(ctx)
	return nil
}
