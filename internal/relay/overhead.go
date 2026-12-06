package relay

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/pool"
)

// Kiro 自带的系统提示：Kiro 在每个请求里加了自己的系统提示（2026-12-02 实测：1M 窗口的 Claude 模型约 1.9K token，
// 200K 的约 4.1K），Claude 模型不报 token 用量、只报上下文占用百分比，按它折算的输入因此比客户端实际发的多。
// 开了"扣除 Kiro 系统提示"（设置 → 价格，默认开）时按模型测出它的大小，记进用量和回给客户端的用量都扣掉
// （见 kiro.Request.SetSystemOverhead），和官方 API 的口径一致。
//
// 测量：某个模型出现按百分比折算的用量、还没测过或上次测量超过 overheadTTL 时，用这次请求的账号在后台发一条
// 极短的请求（不占并发名额），系统提示 = 按百分比折算的输入 − 本地估算的输入。测量请求记进用量（API Key 为
// MeasureKeyID），失败的隔 overheadRetry 再试。结果存在 settings 的 system_overhead 键，重启后沿用。

const (
	// MeasureKeyID 是测量 Kiro 系统提示的请求记进用量时的 API Key ID（真实的 Key 从 1 开始，0 是账号检测）。
	MeasureKeyID       = -1
	measurePrompt      = "Reply with OK."
	measureMaxTokens   = 16
	overheadTTL        = 24 * time.Hour
	overheadRetry      = 10 * time.Minute
	overheadMax        = 100_000 // 测出来不在 (0, overheadMax] 里的当成测量失败
	overheadSettingKey = "system_overhead"
)

// SystemOverhead 是一个模型（Kiro 模型 ID）测出的 Kiro 系统提示大小，MeasuredAt 是测量时间（Unix 毫秒）。
type SystemOverhead struct {
	Model      string `json:"model"`
	Tokens     int    `json:"tokens"`
	MeasuredAt int64  `json:"measured_at"`
}

type overheadTable struct {
	enabled atomic.Bool
	mu      sync.Mutex
	byModel map[string]SystemOverhead
	// nextTry 是各模型最早什么时候可以再发起测量：发起时设成 overheadRetry 之后，测量中的不重复发，失败的隔一会儿再试。
	nextTry map[string]time.Time
	// saveMu 串行化落库，后测完的最后写。
	saveMu sync.Mutex
}

func newOverheadTable() *overheadTable {
	return &overheadTable{byModel: map[string]SystemOverhead{}, nextTry: map[string]time.Time{}}
}

// SetDeductSystemPrompt 开关扣除 Kiro 系统提示，立即生效。
func (r *Relay) SetDeductSystemPrompt(on bool) {
	r.overheads.enabled.Store(on)
}

// LoadSystemOverheads 启动时从库读回各模型的测量结果。库里的不是合法 JSON 时记警告、当作没测过。
func (r *Relay) LoadSystemOverheads(ctx context.Context) error {
	raw, ok, err := r.store.GetSetting(ctx, overheadSettingKey)
	if err != nil || !ok {
		return err
	}
	var list []SystemOverhead
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		slog.WarnContext(ctx, "库里的 Kiro 系统提示测量结果不是合法 JSON，当作没测过", "err", err)
		return nil
	}
	t := r.overheads
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, o := range list {
		if o.Model != "" && o.Tokens > 0 {
			t.byModel[o.Model] = o
		}
	}
	return nil
}

// SystemOverheads 返回各模型测出的 Kiro 系统提示，按模型名排。
func (r *Relay) SystemOverheads() []SystemOverhead {
	t := r.overheads
	t.mu.Lock()
	defer t.mu.Unlock()
	return sortedOverheads(t.byModel)
}

func sortedOverheads(m map[string]SystemOverhead) []SystemOverhead {
	out := make([]SystemOverhead, 0, len(m))
	for _, o := range m {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b SystemOverhead) int { return strings.Compare(a.Model, b.Model) })
	return out
}

// systemOverhead 返回要从 model 的输入里扣掉的系统提示：没开扣除或还没测出时为 0。
func (r *Relay) systemOverhead(model string) int {
	t := r.overheads
	if !t.enabled.Load() {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byModel[model].Tokens
}

// noteContextUsage 在一次按上下文占用折算输入的请求之后调用：开了扣除、这个模型还没测过或测量已过期时，
// 用这次请求的账号在后台测一次。全池暂停时不测。
func (r *Relay) noteContextUsage(account *pool.Account, model string) {
	t := r.overheads
	if !t.enabled.Load() || r.pause.Load() != nil {
		return
	}
	now := time.Now()
	t.mu.Lock()
	o, ok := t.byModel[model]
	if (ok && now.Sub(time.UnixMilli(o.MeasuredAt)) < overheadTTL) || now.Before(t.nextTry[model]) {
		t.mu.Unlock()
		return
	}
	t.nextTry[model] = now.Add(overheadRetry)
	t.mu.Unlock()
	go r.measureOverhead(account, model)
}

// measureOverhead 用 account 发一条测量请求（和账号检测同一条路径，见 probe），算出 model 的系统提示大小并落库。
func (r *Relay) measureOverhead(account *pool.Account, model string) {
	ctx, cancel := context.WithTimeout(logx.WithRequestID(context.Background(), logx.NewRequestID()), probeTimeout)
	defer cancel()
	req := Request{APIKeyID: MeasureKeyID, Messages: &kiro.MessagesRequest{Model: model, MaxTokens: measureMaxTokens,
		Messages: []kiro.Message{{Role: "user", Content: kiro.Content{{Type: "text", Text: measurePrompt}}}}}}
	start := time.Now()
	if e := r.build(ctx, &req, start); e != nil {
		slog.WarnContext(ctx, "测量 Kiro 系统提示失败", "model", model, "err", e.Message)
		return
	}
	res := r.probe(ctx, pool.DetachedLease(account, model), req, &trace{start: start})
	tokens := 0
	u := res.usage
	if u != nil && u.Estimated && u.ContextPercent > 0 {
		// 测量请求不扣系统提示（见 callAccount），按百分比折算的输入 = 系统提示 + 这条请求本身。
		tokens = int(u.InputTokens) - req.built.InputEstimate
	}
	if !res.OK || tokens <= 0 || tokens > overheadMax {
		slog.WarnContext(ctx, "测量 Kiro 系统提示失败，稍后再试", "model", model, "account_id", account.ID,
			"status", res.Status, "kind", res.Kind, "tokens", tokens)
		return
	}
	// 先落库再更新内存：看到新值时库里也已经有了。
	o := SystemOverhead{Model: model, Tokens: tokens, MeasuredAt: time.Now().UnixMilli()}
	t := r.overheads
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	t.mu.Lock()
	next := maps.Clone(t.byModel)
	t.mu.Unlock()
	next[model] = o
	raw, err := json.Marshal(sortedOverheads(next))
	if err == nil {
		err = r.store.SetSetting(ctx, overheadSettingKey, string(raw))
	}
	if err != nil {
		slog.WarnContext(ctx, "保存 Kiro 系统提示的测量结果失败，重启后要重测", "err", err)
	}
	t.mu.Lock()
	t.byModel[model] = o
	delete(t.nextTry, model)
	t.mu.Unlock()
	slog.InfoContext(ctx, "测出 Kiro 系统提示", "model", model, "tokens", tokens, "context_percent", u.ContextPercent)
}
