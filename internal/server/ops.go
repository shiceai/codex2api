package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shiceai/codex2api/internal/config"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upgrade"
)

// 运维页：体检（逐项检查给结论）、服务和存储、进程和主机指标、后台任务。只在管理端打开运维页时读，
// 不碰请求的热路径；指标由后台每 opsSampleInterval 采样一次，最近一小时留在内存里。

// 后台任务的名称，也是运维页任务列表的顺序。
const (
	taskQuotaRefresh = "quota_refresh"
	taskWindowOpen   = "window_open"
	taskResetCredit  = "reset_credit"
	taskProxyCheck   = "proxy_check"
	taskUsagePurge   = "usage_purge"
	taskPriceSync    = "price_sync"
	taskUpdateCheck  = "update_check"
	taskHubVersion   = "hub_version"
)

// taskOrder 里的官方版本检查只在上游适配实现了 upstream.VersionChecker 时登记，自动用卡只在上游有额度重置卡时登记。
var taskOrder = []string{taskQuotaRefresh, taskWindowOpen, taskResetCredit, taskProxyCheck, taskUsagePurge, taskPriceSync, taskUpdateCheck, taskHubVersion}

// taskNames 是体检说明里任务的写法。
var taskNames = map[string]string{
	taskQuotaRefresh: "额度刷新",
	taskWindowOpen:   "窗口开窗",
	taskResetCredit:  "自动用卡",
	taskProxyCheck:   "代理测试",
	taskUsagePurge:   "用量清理",
	taskPriceSync:    "价格同步",
	taskUpdateCheck:  "新版本检查",
	taskHubVersion:   "官方版本检查",
}

// alertTasks 是失败会影响服务的任务：连续失败 taskFailStreak 次时体检给警告。其余（连外网的价格同步、版本检查）
// 失败不影响请求，体检只给提示：受限的网络里它们常年连不上。
var alertTasks = map[string]bool{taskQuotaRefresh: true, taskProxyCheck: true, taskUsagePurge: true}

const (
	opsSampleInterval = 10 * time.Second
	opsSampleKeep     = 360 // 一小时
	taskFailStreak    = 2
	taskRunTimeout    = time.Minute

	// 磁盘剩余不到 10% 或不到 1 GB 时警告并通知（每天最多一次），不到 2% 或不到 200 MB 时体检给错误。
	diskLowRatio      = 0.10
	diskLowBytes      = 1 << 30
	diskCriticalRatio = 0.02
	diskCriticalBytes = 200 << 20
	diskThrottle      = 24 * time.Hour

	// 数据库读一次超过这么久算慢。
	dbSlow = time.Second
	// 这段时间内有用量写入失败时体检给警告（之后又写成功了也提示）。
	usageFailWindow = 24 * time.Hour

	// 请求声明的客户端版本落后官方这么久时体检给提示。
	clientVersionLag = 3 * 24 * time.Hour

	// 状态页的用量记录条数缓存这么久。
	usageCountMaxAge = time.Minute
)

// 体检结论：正常、提示（不影响服务，知道一下）、警告、错误。
const (
	checkOK    = "ok"
	checkInfo  = "info"
	checkWarn  = "warn"
	checkError = "error"
)

// opsCheck 是一项体检。名称和"去处理"的链接由管理端按 ID 给。
type opsCheck struct {
	ID     string `json:"id"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
}

// startOps 登记后台任务、启动指标采样。在 NewService 里、各后台任务启动之前调用。
func (s *Service) startOps(ctx context.Context) {
	s.startedAt = time.Now()
	s.prices.SetTask(ctx, s.tasks.Get(taskPriceSync))
	if !s.cfg.PriceSync {
		s.tasks.Get(taskPriceSync).SetDisabled("已关闭价格同步（CODEX2API_PRICE_SYNC=off）")
	}
	s.tasks.Get(taskPriceSync).SetRun(func(ctx context.Context) error {
		_, err := s.prices.Sync(ctx)
		return err
	})
	s.upgrade.SetTask(s.tasks.Get(taskUpdateCheck))
	s.tasks.Get(taskUpdateCheck).SetRun(func(ctx context.Context) error { return s.upgrade.Check(ctx, 10*time.Second) })
	if s.versions != nil {
		hub := s.tasks.Get(taskHubVersion)
		hub.SetInterval(hubVersionCheckInterval)
		hub.SetRun(s.runHubCheck)
		s.restoreHubVersion(ctx)
	}
	s.tasks.Get(taskProxyCheck).SetInterval(egressRecheck)
	s.restorePurgeTask(ctx)

	s.sampler = ops.NewSampler(s.cfg.DataDir, opsSampleInterval, opsSampleKeep, func(snap ops.Snapshot) { s.checkDiskSpace(snap.Disk) })
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		s.sampler.Run(s.bgStop)
	}()
}

// diskLevel 判断磁盘剩余空间：正常、不足（警告）、快用完（错误）。
func diskLevel(d *ops.Disk) string {
	if d == nil || d.Total <= 0 {
		return checkOK
	}
	ratio := float64(d.Avail) / float64(d.Total)
	switch {
	case ratio < diskCriticalRatio || d.Avail < diskCriticalBytes:
		return checkError
	case ratio < diskLowRatio || d.Avail < diskLowBytes:
		return checkWarn
	}
	return checkOK
}

// checkDiskSpace 在每次采样后检查磁盘空间，不足时通知（同一件事每天最多一次，由通知限频保证）。
func (s *Service) checkDiskSpace(d *ops.Disk) {
	if diskLevel(d) == checkOK {
		return
	}
	s.notifier.Notify(notify.Message{
		Event: notify.EventDiskLow, Title: "磁盘空间不足",
		Fields: []notify.Field{
			{Label: "数据目录", Value: d.Path},
			{Label: "剩余", Value: diskText(d)},
			{Label: "影响", Value: "空间用完后数据库写不进去，用量记录和设置会保存失败"},
		},
		Key: notify.EventDiskLow, Throttle: diskThrottle,
	})
}

// diskText 写成"1.2 GB（共 20 GB 的 6%）"。
func diskText(d *ops.Disk) string {
	return fmt.Sprintf("%s（共 %s 的 %.0f%%）", bytesText(d.Avail), bytesText(d.Total), float64(d.Avail)/float64(d.Total)*100)
}

// bytesText 把字节数写成 KB、MB、GB、TB，保留一位小数。
func bytesText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/unit, 0
	for v >= unit && i < 3 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", v, []string{"KB", "MB", "GB", "TB"}[i])
}

// opsChecks 逐项体检。各项只读内存或小表（账号、代理、通知渠道），能在每次打开概览时跑。
func (s *Service) opsChecks(ctx context.Context) []opsCheck {
	checks := []opsCheck{
		s.checkOpsDatabase(ctx),
		s.checkOpsDisk(),
		s.checkOpsAccounts(ctx),
		s.checkOpsPoolPause(),
		s.checkOpsProxies(ctx),
		s.checkOpsTasks(),
	}
	if s.versions != nil {
		checks = append(checks, s.checkOpsClientVersion())
	}
	return append(checks,
		s.checkOpsNotify(ctx),
		s.checkOpsAdminAuth(),
		s.checkOpsMigrations(),
	)
}

func (s *Service) checkOpsDatabase(ctx context.Context) opsCheck {
	c := opsCheck{ID: "database", Level: checkOK}
	start := time.Now()
	if err := s.store.Ping(ctx); err != nil {
		c.Level, c.Detail = checkError, "读不了数据库："+err.Error()
		return c
	}
	took := time.Since(start)
	w := s.relay.UsageWriteStatus()
	switch {
	case !w.LastErrorAt.IsZero() && w.LastErrorAt.After(w.LastOKAt):
		c.Level, c.Detail = checkError, "用量记录写入失败："+w.LastError
	case !w.LastErrorAt.IsZero() && time.Since(w.LastErrorAt) < usageFailWindow:
		c.Level, c.Detail = checkWarn, fmt.Sprintf("启动以来有 %d 条用量记录没写进去，最近一次：%s", w.Failed+w.Dropped, w.LastError)
	case took > dbSlow:
		c.Level, c.Detail = checkWarn, fmt.Sprintf("数据库响应慢：读一次用了 %.1f 秒", took.Seconds())
	default:
		c.Detail = fmt.Sprintf("读取 %d ms", max(took.Milliseconds(), 1))
		if !w.LastOKAt.IsZero() {
			c.Detail += "，用量记录写入正常"
		}
	}
	return c
}

func (s *Service) checkOpsDisk() opsCheck {
	c := opsCheck{ID: "disk", Level: checkOK}
	d := s.sampler.LatestDisk()
	if d == nil {
		c.Level, c.Detail = checkInfo, "读不到数据目录所在磁盘的容量"
		return c
	}
	switch c.Level = diskLevel(d); c.Level {
	case checkError:
		c.Detail = "磁盘空间快用完了：剩余 " + diskText(d)
	case checkWarn:
		c.Detail = "磁盘空间不足：剩余 " + diskText(d)
	default:
		c.Detail = "剩余 " + diskText(d)
	}
	return c
}

func (s *Service) checkOpsAccounts(ctx context.Context) opsCheck {
	c := opsCheck{ID: "accounts", Level: checkOK}
	accounts, err := s.store.ListAccounts(ctx, s.enc)
	if err != nil {
		c.Level, c.Detail = checkError, "读取账号失败："+err.Error()
		return c
	}
	ready := 0
	for _, a := range accounts {
		if a.Enabled() {
			ready++
		}
	}
	switch {
	case len(accounts) == 0:
		c.Level, c.Detail = checkError, "还没有账号，请求都会失败"
	case ready == 0:
		c.Level, c.Detail = checkError, fmt.Sprintf("没有可用账号：%d 个账号都已停用或没同步", len(accounts))
	default:
		c.Detail = fmt.Sprintf("可用 %d 个，共 %d 个", ready, len(accounts))
	}
	return c
}

func (s *Service) checkOpsPoolPause() opsCheck {
	c := opsCheck{ID: "pool_pause", Level: checkOK}
	if p := s.relay.PoolPause(); p != nil {
		c.Level, c.Detail = checkWarn, "账号被条款封禁后号池暂停中，所有请求返回 503"
		return c
	}
	if s.relay.Policy().TOSPause {
		c.Detail = "未暂停，封禁保护已开启"
	} else {
		c.Detail = "未暂停"
	}
	return c
}

func (s *Service) checkOpsProxies(ctx context.Context) opsCheck {
	c := opsCheck{ID: "proxies", Level: checkOK}
	proxies, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		c.Level, c.Detail = checkError, "读取代理失败："+err.Error()
		return c
	}
	var enabled int
	var failed []string
	for _, p := range proxies {
		if p.Status != store.StatusEnabled {
			continue
		}
		enabled++
		if p.CheckError != "" {
			failed = append(failed, proxyLabel(p))
		}
	}
	switch {
	case enabled == 0:
		c.Detail = "没有启用的代理"
	case len(failed) > 0:
		c.Level, c.Detail = checkWarn, fmt.Sprintf("%d 个代理最近测试没通过：%s", len(failed), joinNames(failed, 3))
	default:
		c.Detail = fmt.Sprintf("%d 个启用的代理最近测试都通过了", enabled)
	}
	return c
}

// joinNames 用顿号连起前 n 个名称，多的写"等"。
func joinNames(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, "、")
	}
	return strings.Join(names[:n], "、") + " 等"
}

func (s *Service) checkOpsTasks() opsCheck {
	c := opsCheck{ID: "tasks", Level: checkOK, Detail: "运行正常"}
	var warn, info []string
	for _, v := range s.tasks.Views() {
		if v.Disabled != "" || v.Streak == 0 {
			continue
		}
		name := taskNames[v.Name]
		if alertTasks[v.Name] && v.Streak >= taskFailStreak {
			warn = append(warn, fmt.Sprintf("%s连续失败 %d 次：%s", name, v.Streak, v.LastError))
		} else if !alertTasks[v.Name] {
			info = append(info, name)
		}
	}
	switch {
	case len(warn) > 0:
		c.Level, c.Detail = checkWarn, strings.Join(warn, "；")
	case len(info) > 0:
		c.Level, c.Detail = checkInfo, strings.Join(info, "、")+"最近失败，不影响请求"
	}
	return c
}

// checkOpsClientVersion 看请求声明的客户端版本有没有落后官方太久（clientVersionLag）：适配换用新版本前要先核对，
// 落后几个小时是常态，落后几天一般要等新版程序。
func (s *Service) checkOpsClientVersion() opsCheck {
	c := opsCheck{ID: "client_version", Level: checkOK}
	cur := s.versions.ClientVersion()
	latest, since := s.versions.VersionLag()
	switch {
	case cur == "":
		c.Detail = "还没查过官方版本"
	case latest == "":
		c.Detail = "请求声明 " + cur
	case since.IsZero():
		c.Detail = "请求声明 " + cur + "，和官方最新一致"
	case time.Since(since) >= clientVersionLag:
		c.Level = checkInfo
		c.Detail = fmt.Sprintf("官方最新 %s，请求还声明 %s，已落后 %d 天：有新版程序时在线升级", latest, cur, int(time.Since(since)/(24*time.Hour)))
	default:
		c.Detail = fmt.Sprintf("官方最新 %s，请求声明 %s，新版本还在核对", latest, cur)
	}
	return c
}

func (s *Service) checkOpsNotify(ctx context.Context) opsCheck {
	c := opsCheck{ID: "notify", Level: checkOK}
	channels, err := s.store.ListNotifyChannels(ctx, s.enc)
	if err != nil {
		c.Level, c.Detail = checkError, "读取通知渠道失败："+err.Error()
		return c
	}
	var enabled int
	var failing []string
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		enabled++
		if ch.LastError != "" {
			failing = append(failing, ch.Name)
		}
	}
	switch {
	case enabled == 0 && s.relay.Policy().TOSPause:
		c.Level, c.Detail = checkWarn, "开了封禁保护但没有启用的通知渠道：号池暂停时收不到通知"
	case enabled == 0:
		c.Level, c.Detail = checkInfo, "没有启用的通知渠道：账号被封、没号可用时收不到通知"
	case len(failing) > 0:
		c.Level, c.Detail = checkWarn, fmt.Sprintf("%s 最近一次发送失败", joinNames(failing, 3))
	default:
		c.Detail = fmt.Sprintf("%d 个渠道，最近发送正常", enabled)
	}
	return c
}

func (s *Service) checkOpsAdminAuth() opsCheck {
	c := opsCheck{ID: "admin_auth", Level: checkOK}
	switch {
	case s.cfg.AllowNoAdminAuth:
		c.Level, c.Detail = checkWarn, "管理端没有口令（CODEX2API_ALLOW_NO_ADMIN_AUTH），只适合本机开发"
	case config.AdminPasswordWeakness(s.cfg.AdminPassword) != "":
		c.Level, c.Detail = checkWarn, "管理口令太弱："+config.AdminPasswordWeakness(s.cfg.AdminPassword)
	case len(s.adminAllow) > 0:
		c.Detail = "已设置管理口令，只允许白名单地址访问"
	default:
		c.Detail = "已设置管理口令"
	}
	return c
}

func (s *Service) checkOpsMigrations() opsCheck {
	c := opsCheck{ID: "migrations", Level: checkOK, Detail: "数据库结构和当前程序一致"}
	if unknown := s.store.UnknownMigrations(); len(unknown) > 0 {
		c.Level = checkError
		c.Detail = fmt.Sprintf("数据库被更新的版本改过结构（%d 个当前程序不认识的迁移），当前程序可能不兼容", len(unknown))
	}
	return c
}

// opsServiceView 是服务信息。
type opsServiceView struct {
	Version     string   `json:"version"`
	BaseVersion string   `json:"base_version,omitempty"`
	Deployment  string   `json:"deployment"`
	StartedAt   int64    `json:"started_at"`
	GoVersion   string   `json:"go_version"`
	OS          string   `json:"os"`
	Arch        string   `json:"arch"`
	PID         int      `json:"pid"`
	DataDir     string   `json:"data_dir"`
	Addrs       []string `json:"addrs"`
	GOMAXPROCS  int      `json:"gomaxprocs"`
}

// opsStorageView 是状态页"存储"卡片的数据。磁盘容量在 Metrics.Disk。
type opsStorageView struct {
	// DBBytes 是数据库文件（含预写日志）的大小。
	DBBytes      int64             `json:"db_bytes"`
	UsageRecords int64             `json:"usage_records"`
	Retention    retentionSettings `json:"retention"`
	// BackupBytes 是升级前数据库备份的合计大小，没有备份时为 0。
	BackupBytes int64 `json:"backup_bytes"`
	// KeyFile 为真表示加密密钥是数据目录里的 codex2api.key（没配 CODEX2API_ENCRYPTION_KEY），备份时要一起保管。
	KeyFile bool `json:"key_file"`
}

// opsStatusView 是运维页"状态"标签的数据。
type opsStatusView struct {
	Checks           []opsCheck     `json:"checks"`
	Service          opsServiceView `json:"service"`
	Storage          opsStorageView `json:"storage"`
	Metrics          ops.Snapshot   `json:"metrics"`
	History          []ops.Point    `json:"history"`
	SampleIntervalMs int64          `json:"sample_interval_ms"`
}

func (s *Service) adminOpsStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	up := s.upgrade.View()
	dir, err := filepath.Abs(s.cfg.DataDir)
	if err != nil {
		dir = s.cfg.DataDir
	}
	snap, history := s.sampler.Latest()
	writeJSON(w, http.StatusOK, opsStatusView{
		Checks: s.opsChecks(ctx),
		Service: opsServiceView{
			Version: up.Version, BaseVersion: up.BaseVersion, Deployment: up.Deployment,
			StartedAt: s.startedAt.UnixMilli(), GoVersion: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH,
			PID: os.Getpid(), DataDir: dir, Addrs: s.cfg.Addrs, GOMAXPROCS: runtime.GOMAXPROCS(0),
		},
		Storage: opsStorageView{
			DBBytes: s.dbBytes(), UsageRecords: s.usageRecords(ctx), Retention: s.retentionSettings(ctx),
			BackupBytes: dirBytes(upgrade.BackupDir(s.cfg.DataDir)), KeyFile: s.cfg.EncryptionKey == "",
		},
		Metrics:          snap,
		History:          history,
		SampleIntervalMs: s.sampler.Interval().Milliseconds(),
	})
}

// adminOpsChecks 只返回体检结果，概览页用它判断要不要提示。
func (s *Service) adminOpsChecks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"checks": s.opsChecks(r.Context())})
}

// usageCountCache 缓存用量记录条数：要数一遍表，状态页每 15 秒刷新一次，不必每次都数。
type usageCountCache struct {
	mu sync.Mutex
	at time.Time
	n  int64
}

// usageRecords 返回用量记录条数，缓存 usageCountMaxAge；读失败时返回上次的值。
func (s *Service) usageRecords(ctx context.Context) int64 {
	c := &s.usageCount
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < usageCountMaxAge {
		return c.n
	}
	st, err := s.store.UsageStorageStats(ctx, 0)
	if err != nil {
		slog.WarnContext(ctx, "统计用量记录条数失败", "err", err)
		return c.n
	}
	c.n, c.at = st.Records, time.Now()
	return c.n
}

// dirBytes 是目录里所有文件的合计大小，目录不存在时为 0。
func dirBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			n += fi.Size()
		}
		return nil
	})
	return n
}

func (s *Service) adminOpsTasks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tasks": s.tasks.Views()})
}

// adminRunOpsTask 立即运行一个任务（价格同步、新版本检查、官方版本检查），等它跑完返回任务列表；
// 任务自己的失败写在任务的结果里，不当作接口错误。
func (s *Service) adminRunOpsTask(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	task := s.tasks.Get(name)
	if task == nil {
		adminError(w, http.StatusNotFound, "没有这个任务")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), taskRunTimeout)
	defer cancel()
	if err := task.Run(ctx); err != nil {
		if errors.Is(err, ops.ErrTaskRunning) {
			adminError(w, http.StatusConflict, err.Error())
			return
		}
		if !task.View().CanRun {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		slog.WarnContext(ctx, "手动运行后台任务失败", "task", name, "err", err)
	}
	s.adminOpsTasks(w, r)
}
