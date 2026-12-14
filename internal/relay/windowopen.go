package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/ops"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 窗口开窗：额度窗口（如 5 小时）从第一次使用开始计时，空着时不走。开窗是在窗口空着时发一条很短的请求让它开始计时，
// 早开早重置。两种：
//   - 重置后开窗（按账号、按窗口设，store.QuotaSetting.OpenModel）：整个账号共用的窗口重置 openDelay 后还没人用，
//     就用设的模型发一条。同一账号同时到期的几个窗口只发一条（它们共用请求的用量）。
//   - 定时开窗（Policy.WindowOpen）：按 cron 在设定的时刻给所有可用账号各发一条，跳过额度用完的和短窗口已经在
//     计时的。
//
// 开窗请求和账号检测一样走正常的调用路径（callAccount），失败按通用的失败处理生效（冷却、停用），但不记用量；
// 每轮的结果记进运维页的后台任务。封禁后全池暂停期间不开窗。

const (
	openTick = 30 * time.Second
	// openDelay 是窗口重置后等多久还没人用才开窗，也是到期但没能开窗时再看的间隔。
	openDelay   = 5 * time.Minute
	openTimeout = 30 * time.Second
	// openActiveMargin：定时开窗时，短窗口（长度不超过 openShortMax）已有用量、离重置还超过这么久的，算已在计时，跳过。
	openActiveMargin = 30 * time.Minute
	openShortMax     = 24 * time.Hour
	// openPrompt 是开窗请求的内容。
	openPrompt = "hello"
	// openCursorKey 是定时开窗上次运行的时刻存在 settings 里的键，值是"时区 墙钟时间"（如"Asia/Shanghai 2006-01-02 15:04"）：
	// 同一分钟只运行一次，重启后也不重跑，夏令时回拨时重复的墙钟时间也只运行一次。换了时区后不和旧时区的比。
	openCursorKey = "window_open_cursor"
	cronWallFmt   = "2006-01-02 15:04"
)

// openGap 是同一轮里两个账号开窗之间的间隔（测试里改小）。
var openGap = 2 * time.Second

// WindowOpenSchedule 是定时开窗的设置：Enabled 时按 Cron（Timezone 的墙钟时间）用 Model 给所有可用账号开窗。
type WindowOpenSchedule struct {
	Enabled  bool
	Cron     []string
	Model    string
	Timezone string
}

// windowOpener 是后台开窗协程的状态。
type windowOpener struct {
	cancel context.CancelFunc
	done   chan struct{}
	task   *ops.Task
	// mu 让后台循环和"立即运行"不同时跑。
	mu sync.Mutex
	// cursor 是定时开窗上次运行的时刻（同 openCursorKey 的值），只在 mu 里访问。
	cursor string
}

// StartWindowOpen 启动后台开窗，Close 时停止。只调用一次，在 Reload 之后。task 记每轮开窗的结果，可为 nil。
func (r *Relay) StartWindowOpen(task *ops.Task) {
	ctx, cancel := context.WithCancel(context.Background())
	o := &windowOpener{cancel: cancel, done: make(chan struct{}), task: task}
	if v, ok, err := r.store.GetSetting(ctx, openCursorKey); err == nil && ok {
		o.cursor = v
	}
	task.SetInterval(openTick)
	task.SetNext(time.Now().Add(openTick))
	r.opener = o
	go func() {
		defer close(o.done)
		t := time.NewTicker(openTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				o.mu.Lock()
				r.openWindows(ctx, o, now)
				o.mu.Unlock()
				o.task.SetNext(time.Now().Add(openTick))
			}
		}
	}()
}

// stopWindowOpen 停止后台开窗并等它退出，ctx 到期则不再等。
func (r *Relay) stopWindowOpen(ctx context.Context) {
	o := r.opener
	if o == nil {
		return
	}
	o.cancel()
	select {
	case <-o.done:
	case <-ctx.Done():
	}
}

// openWindows 是后台的一轮：先看定时开窗这一分钟要不要运行，再看各账号的重置后开窗。真的发了开窗请求时记进 o.task。
func (r *Relay) openWindows(ctx context.Context, o *windowOpener, now time.Time) {
	sched := r.Policy().WindowOpen
	accounts := r.pool.Accounts()
	resetOn := false
	for _, a := range accounts {
		if len(openSettings(a)) > 0 {
			resetOn = true
			break
		}
	}
	if !sched.Enabled && !resetOn {
		o.task.SetDisabled("没开定时开窗，也没有账号设重置后开窗")
		return
	}
	o.task.SetDisabled("")
	if r.PoolPause() != nil {
		return
	}
	var sum openSummary
	defer func() {
		if sum.done != nil {
			sum.done(sum.note(), sum.err())
		}
	}()
	if sched.Enabled && r.claimCronSlot(ctx, o, sched, now) {
		sum.begin(o.task)
		r.openScheduled(ctx, sched.Model, now, &sum)
	}
	if ctx.Err() != nil || !resetOn {
		return
	}
	progress, err := r.store.WindowOpens(ctx)
	if err != nil {
		slog.WarnContext(ctx, "读取开窗进度失败", "err", err)
		return
	}
	changed := false
	for _, a := range r.pool.Accounts() {
		if ctx.Err() != nil {
			return
		}
		if len(openSettings(a)) == 0 {
			continue
		}
		res := r.openAfterReset(ctx, a, progress[a.ID], time.Now(), &sum, o.task)
		changed = changed || res
	}
	if changed {
		r.reloadAndReconcile(ctx)
	}
}

// claimCronSlot 判断定时开窗这一分钟要不要运行：按设置的时区，这一分钟匹配任一表达式、并且晚于上次运行的时刻。
// 要运行时记下这一分钟（落库），同一分钟不再运行。
func (r *Relay) claimCronSlot(ctx context.Context, o *windowOpener, s WindowOpenSchedule, now time.Time) bool {
	if s.Model == "" || len(s.Cron) == 0 {
		return false
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return false
	}
	crons, err := ParseCrons(s.Cron)
	if err != nil {
		return false
	}
	local := now.In(loc)
	wall := local.Format(cronWallFmt)
	if tz, last, ok := strings.Cut(o.cursor, " "); ok && tz == s.Timezone && wall <= last {
		return false
	}
	match := false
	for _, c := range crons {
		if c.Matches(local) {
			match = true
			break
		}
	}
	if !match {
		return false
	}
	o.cursor = s.Timezone + " " + wall
	if err := r.store.SetSetting(ctx, openCursorKey, o.cursor); err != nil {
		slog.WarnContext(ctx, "保存定时开窗的运行时刻失败", "err", err)
	}
	return true
}

// openSummary 汇总一轮开窗的结果，第一次真的要发请求时才在后台任务里开始记一次运行。
type openSummary struct {
	done                                        func(string, error)
	opened, failed, skippedActive, skippedQuota int
	lastErr                                     error
}

func (s *openSummary) begin(task *ops.Task) {
	if s.done == nil {
		s.done = task.Begin()
	}
}

func (s *openSummary) note() string {
	parts := []string{fmt.Sprintf("开窗 %d 个账号", s.opened)}
	if s.skippedActive > 0 {
		parts = append(parts, fmt.Sprintf("%d 个窗口已在计时", s.skippedActive))
	}
	if s.skippedQuota > 0 {
		parts = append(parts, fmt.Sprintf("%d 个额度用完或到了调度上限", s.skippedQuota))
	}
	return strings.Join(parts, "，")
}

func (s *openSummary) err() error {
	if s.failed == 0 {
		return nil
	}
	return fmt.Errorf("%d 个账号失败，最近一个：%w", s.failed, s.lastErr)
}

// openScheduled 是定时开窗的一次运行（now 是这一轮的时间）：给所有可用账号各发一条，跳过额度用完的、短窗口已在
// 计时的和目录里没有这个模型的。
func (r *Relay) openScheduled(ctx context.Context, model string, now time.Time, sum *openSummary) {
	first := true
	for _, a := range r.pool.Accounts() {
		if _, ok := a.Model(model); !ok {
			continue
		}
		windows := a.Quota()
		if openBlocked(windows, a.QuotaSettings, model, now) {
			sum.skippedQuota++
			continue
		}
		if shortWindowActive(windows, now) {
			sum.skippedActive++
			continue
		}
		if !first {
			select {
			case <-ctx.Done():
				return
			case <-time.After(openGap):
			}
		}
		first = false
		if err := r.sendOpen(ctx, a, model); err != nil {
			sum.failed++
			sum.lastErr = fmt.Errorf("账号 #%d %w", a.ID, err)
			continue
		}
		sum.opened++
		r.noteScheduledOpen(ctx, a, time.Now())
		if ctx.Err() != nil {
			return
		}
	}
}

// openBlocked 判断这个模型现在不该开窗：适用于它的窗口有用完的，或到了调度上限的（上限在 settings 里）。
func openBlocked(windows []upstream.QuotaWindow, settings map[string]store.QuotaSetting, model string, now time.Time) bool {
	for _, w := range windows {
		if w.Applies(model) && (w.Remaining <= 0 || w.Capped(settings[w.Name].Limit, now)) {
			return true
		}
	}
	return false
}

// shortWindowActive 判断账号有没有正在计时的短窗口：整个账号共用、长度不超过 openShortMax、已有用量、离重置还超过
// openActiveMargin。已用 0% 可能是取整，也可能是空闲的窗口，不算在计时。
func shortWindowActive(windows []upstream.QuotaWindow, now time.Time) bool {
	for _, w := range windows {
		if len(w.Models) == 0 && w.Period > 0 && w.Period <= openShortMax && w.Remaining < 1 &&
			w.Reset.After(now.Add(openActiveMargin)) {
			return true
		}
	}
	return false
}

// noteScheduledOpen 在定时开窗成功后，把账号设了重置后开窗的窗口记成刚开过窗（这一轮不用再开）。
func (r *Relay) noteScheduledOpen(ctx context.Context, a *pool.Account, now time.Time) {
	settings := openSettings(a)
	if len(settings) == 0 {
		return
	}
	all, err := r.store.WindowOpens(ctx)
	if err != nil {
		return
	}
	prog := maps.Clone(all[a.ID])
	if prog == nil {
		prog = map[string]store.WindowOpen{}
	}
	windows := openWindowsOf(a.Quota(), settings)
	for _, w := range windows {
		p := prog[w.Name]
		p.OpenedAt = now.UnixMilli()
		prog[w.Name] = p
	}
	reconcileOpens(prog, windows, quotaObservedAt(a), r.pool.LastSuccess(a.ID))
	if err := r.store.SaveWindowOpens(ctx, a.ID, prog); err != nil {
		slog.WarnContext(ctx, "保存开窗进度失败", "account_id", a.ID, "err", err)
	}
}

// openSettings 返回账号设了重置后开窗的窗口：窗口名 → 模型。
func openSettings(a *pool.Account) map[string]string {
	var out map[string]string
	for name, s := range a.QuotaSettings {
		if s.OpenModel == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = s.OpenModel
	}
	return out
}

// openWindowsOf 返回设了重置后开窗、整个账号共用的窗口（按模型分的窗口不开：一条请求只算在发的那个模型上）。
func openWindowsOf(windows []upstream.QuotaWindow, settings map[string]string) []upstream.QuotaWindow {
	var out []upstream.QuotaWindow
	for _, w := range windows {
		if len(w.Models) == 0 && settings[w.Name] != "" {
			out = append(out, w)
		}
	}
	return out
}

// quotaObservedAt 是账号额度的查询时间，没查过时为零值。
func quotaObservedAt(a *pool.Account) time.Time {
	if a.QuotaRefreshedAt <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(a.QuotaRefreshedAt)
}

func unixMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// usedPercent 是窗口已用的百分比。
func usedPercent(w upstream.QuotaWindow) float64 { return (1 - w.Remaining) * 100 }

// reconcileOpens 按最新的额度（observedAt 时查到的）和账号最近一次成功使用的时间（lastUse）更新各窗口的开窗进度：
//   - 已登记本轮重置时间的：本轮看到过用量、新额度在登记的重置时间之前归零（上游提前重置了），把重置时间改成看到
//     归零的时间；重置之后有人用过（成功的请求或开过窗），或者额度显示新一轮已有用量，这一轮就处理完了；
//   - 还没登记的：登记查到的重置时间（空闲窗口的重置时间会随查询往后滚，登记后不再跟着推迟），比处理完的那一轮晚才登记。
func reconcileOpens(prog map[string]store.WindowOpen, windows []upstream.QuotaWindow, observedAt, lastUse time.Time) {
	obs := unixMs(observedAt)
	for _, w := range windows {
		p := prog[w.Name]
		reset := unixMs(w.Reset)
		used := usedPercent(w) > 0 || w.Remaining <= 0
		if p.ResetAt != 0 {
			if p.ObservedUsed && usedPercent(w) == 0 && w.Remaining > 0 && obs != 0 && obs < p.ResetAt {
				p.ResetAt, p.RetryAt, p.ObservedUsed = obs, 0, false
				prog[w.Name] = p
				continue
			}
			last := max(unixMs(lastUse), p.OpenedAt)
			if last >= p.ResetAt || (reset > p.ResetAt && obs >= p.ResetAt && usedPercent(w) > 0) {
				p.CompletedAt = max(p.CompletedAt, p.ResetAt)
				p.ResetAt, p.RetryAt, p.ObservedUsed = 0, 0, false
			} else {
				p.ObservedUsed = p.ObservedUsed || used
			}
		}
		if p.ResetAt == 0 && reset != 0 && reset > p.CompletedAt {
			p.ResetAt, p.RetryAt, p.ObservedUsed = reset, 0, used
		}
		prog[w.Name] = p
	}
}

// dueOpens 返回到期要开窗的窗口名（按名字排序前的顺序无关紧要）：登记的重置时间过了 openDelay、没在等重试、开窗模型在
// 账号的目录里。
func dueOpens(prog map[string]store.WindowOpen, settings map[string]string, a *pool.Account, now time.Time) []string {
	var out []string
	ms := now.UnixMilli()
	for name, model := range settings {
		p, ok := prog[name]
		if !ok || p.ResetAt == 0 || ms-p.ResetAt < openDelay.Milliseconds() || (p.RetryAt != 0 && ms < p.RetryAt) {
			continue
		}
		if _, ok := a.Model(model); !ok {
			continue
		}
		out = append(out, name)
	}
	return out
}

// openAfterReset 处理一个账号的重置后开窗，返回是否写过账号的额度（要重新加载号池）。
func (r *Relay) openAfterReset(ctx context.Context, a *pool.Account, saved map[string]store.WindowOpen, now time.Time,
	sum *openSummary, task *ops.Task) bool {
	settings := openSettings(a)
	prog := maps.Clone(saved)
	if prog == nil {
		prog = map[string]store.WindowOpen{}
	}
	// 不再开窗的窗口不留进度。
	for name := range prog {
		if settings[name] == "" {
			delete(prog, name)
		}
	}
	reconcileOpens(prog, openWindowsOf(a.Quota(), settings), quotaObservedAt(a), r.pool.LastSuccess(a.ID))
	due := dueOpens(prog, settings, a, now)
	// 先把到期的推迟一个间隔：这次没能开窗（额度刷新失败、账号不能用）时过一会儿再看，不每轮都打上游。
	resets := map[string]int64{}
	for _, name := range due {
		p := prog[name]
		resets[name] = p.ResetAt
		p.RetryAt = now.Add(openDelay).UnixMilli()
		prog[name] = p
	}
	save := func() bool {
		if maps.Equal(prog, saved) {
			return true
		}
		if err := r.store.SaveWindowOpens(ctx, a.ID, prog); err != nil {
			slog.WarnContext(ctx, "保存开窗进度失败", "account_id", a.ID, "err", err)
			return false
		}
		saved = maps.Clone(prog)
		return true
	}
	if !save() || len(due) == 0 {
		return false
	}

	// 开窗前先查一次额度，按最新的窗口决定。
	sum.begin(task)
	qctx, cancel := context.WithTimeout(ctx, quotaCallTimeout)
	snap, changed, err := r.refreshAccount(qctx, a.Account, upstream.PartQuota, false)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "开窗前查额度失败", "account_id", a.ID, "err", err)
		sum.failed++
		sum.lastErr = fmt.Errorf("账号 #%d 查额度失败：%w", a.ID, err)
		return changed
	}
	windows := snap.Quota
	if windows == nil {
		windows = a.Quota()
	} else {
		r.pool.SetQuota(a.ID, windows)
	}
	now = time.Now()
	reconcileOpens(prog, openWindowsOf(windows, settings), now, r.pool.LastSuccess(a.ID))
	model := ""
	for _, name := range due {
		p := prog[name]
		if p.ResetAt != resets[name] {
			continue // 重置后已经有人用过了
		}
		for _, w := range windows {
			if w.Name == name && len(w.Models) == 0 && w.Remaining > 0 {
				model = settings[name]
				break
			}
		}
		if model != "" {
			break
		}
	}
	if model == "" {
		save()
		return changed
	}
	if openBlocked(windows, a.QuotaSettings, model, now) {
		sum.skippedQuota++
		save()
		return changed
	}
	// 先把这几个窗口记成处理完再发请求：超时、出错或重启后不重发结果不明的请求，到下一轮重置再看。
	for _, name := range due {
		if p := prog[name]; p.ResetAt == resets[name] {
			p.CompletedAt = max(p.CompletedAt, p.ResetAt)
			p.ResetAt, p.RetryAt, p.ObservedUsed = 0, 0, false
			prog[name] = p
		}
	}
	if !save() {
		return changed
	}
	if err := r.sendOpen(ctx, a, model); err != nil {
		sum.failed++
		sum.lastErr = fmt.Errorf("账号 #%d %w", a.ID, err)
		return changed
	}
	sum.opened++
	opened := time.Now()
	for _, w := range openWindowsOf(windows, settings) {
		p := prog[w.Name]
		p.OpenedAt = opened.UnixMilli()
		prog[w.Name] = p
	}
	reconcileOpens(prog, openWindowsOf(windows, settings), now, r.pool.LastSuccess(a.ID))
	save()
	select {
	case <-ctx.Done():
	case <-time.After(openGap):
	}
	return changed
}

// openBody 是开窗用的 Responses 请求体：一句很短的用户消息，推理强度用最低的 low（未实抓核对：官方客户端没有开窗请求，
// 请求体照普通对话经适配改写后发出）。
func openBody(model string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"model":     model,
		"reasoning": map[string]any{"effort": "low"},
		"input": []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": openPrompt}}}},
	})
	return raw
}

// sendOpen 用账号发一条开窗请求，等到响应完整结束才算成功。失败按通用的失败处理生效（冷却、停用），不记用量。
func (r *Relay) sendOpen(ctx context.Context, a *pool.Account, model string) error {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	req := Request{Body: openBody(model), Model: model, APIKeyID: ProbeKeyID}
	err := r.openCall(ctx, pool.DetachedLease(a, model), req, false)
	if err != nil {
		slog.WarnContext(ctx, "开窗失败", "account_id", a.ID, "model", model, "err", err)
	} else {
		slog.InfoContext(ctx, "已开窗", "account_id", a.ID, "model", model)
	}
	return err
}

// openCall 发出开窗请求并处理结果，reauthed 表示已经因上游拒绝访问令牌强制刷新过。
func (r *Relay) openCall(ctx context.Context, lease *pool.Lease, req Request, reauthed bool) error {
	cfg := r.config()
	up, err := r.callAccount(ctx, cfg, lease, req)
	if err != nil {
		var tf *upstream.Failure
		if errors.As(err, &tf) {
			d := decide(*tf, cfg.policy, time.Now())
			r.applyDecision(ctx, lease.Account, lease.Model, *tf, d, cfg.policy, false)
			return fmt.Errorf("%s：%s", tf.Kind, tf.Message)
		}
		r.transportFailure(ctx, lease.Account.ID, err)
		return err
	}
	var ue upstream.Failure
	if up.Stream != nil {
		_, err := upstream.Collect(up.Stream)
		up.Body.Close()
		var se *upstream.StreamError
		switch {
		case err == nil:
			r.pool.NoteSuccess(lease.Account.ID, 0)
			return nil
		case errors.As(err, &se):
			ue = se.Failure
		default:
			r.transportFailure(ctx, lease.Account.ID, err)
			return err
		}
	} else {
		raw, _ := io.ReadAll(io.LimitReader(up.Body, errorBodyLimit))
		up.Body.Close()
		ue = r.up.Classify(up.Status, up.Header, raw, time.Now())
	}
	if ue.Kind == upstream.KindUnauthorized && !reauthed {
		if rerr := r.forceToken(ctx, lease.Account); rerr == nil {
			return r.openCall(ctx, lease, req, true)
		} else {
			var rf *upstream.Failure
			if errors.As(rerr, &rf) {
				ue = *rf
			}
		}
	}
	d := decide(ue, cfg.policy, time.Now())
	r.applyDecision(ctx, lease.Account, lease.Model, ue, d, cfg.policy, false)
	return fmt.Errorf("%d %s：%s", ue.Status, ue.Kind, ue.Message)
}
