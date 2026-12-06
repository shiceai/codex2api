package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/pool"
)

// 账号检测：用指定账号发一条测试消息，看它现在能不能正常生成。
const (
	probePrompt    = "Hi"
	probeMaxTokens = 64
	probeTimeout   = 60 * time.Second
	probeReplyLen  = 200
	// ProbeKeyID 是账号检测记进用量时的 API Key ID：真实的 Key 从 1 开始，0 表示管理端的账号检测。
	ProbeKeyID = 0
)

// ErrProbeModel 表示检测的模型不在账号的模型目录里。
var ErrProbeModel = errors.New("relay: model not in account catalog")

// ProbeResult 是一次账号检测的结果。Kind 是失败分类（同用量记录的结果分类）。
type ProbeResult struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	Status    int    `json:"status,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Message   string `json:"message,omitempty"`
	Reply     string `json:"reply,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
	// CooldownMs、Disabled 是这次检测失败引起的冷却和停用（停用原因），和正常请求一样生效。
	CooldownMs int64  `json:"cooldown_ms,omitempty"`
	Disabled   string `json:"disabled,omitempty"`
	// usage 是成功时上游的用量（测量 Kiro 系统提示用）。
	usage *kiro.Usage
}

// Probe 用指定账号发一条测试消息（非流式），model 是账号目录里的模型 ID，req 带管理端调用方（ClientIP、UserAgent）。
// 和正常请求走同一条调用路径（callAccount），请求形态完全一样，结果也一样生效：限流、额度耗尽冷却，账号被停用、
// Key 失效停用。拿到上游响应的检测记进用量（API Key 为 ProbeKeyID），和正常请求一样；连接失败的不记（正常请求也不记）。
// 不选号、不占并发名额、不看冷却；停用的账号也能检测（确认是否恢复），通过后不自动启用。每次检测都消耗真实额度，
// 只由管理端手动触发。账号不存在返回 store.ErrNotFound，模型不在目录里返回 ErrProbeModel。
func (r *Relay) Probe(ctx context.Context, accountID int64, model string, req Request) (ProbeResult, error) {
	a, err := r.store.GetAccount(ctx, r.enc, accountID)
	if err != nil {
		return ProbeResult{}, err
	}
	account := pool.NewAccount(a)
	if _, ok := account.Model(model); !ok {
		return ProbeResult{}, ErrProbeModel
	}
	req.Messages = &kiro.MessagesRequest{Model: model, MaxTokens: probeMaxTokens,
		Messages: []kiro.Message{{Role: "user", Content: kiro.Content{{Type: "text", Text: probePrompt}}}}}
	req.Stream, req.APIKeyID = false, ProbeKeyID
	start := time.Now()
	if e := r.build(ctx, &req, start); e != nil {
		return ProbeResult{}, e
	}

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	res := r.probe(ctx, pool.DetachedLease(account, model), req, &trace{start: start})
	res.Model = model
	res.LatencyMs = time.Since(start).Milliseconds()
	slog.InfoContext(ctx, "账号检测", "account_id", accountID, "model", model, "ok", res.OK, "status", res.Status,
		"kind", res.Kind, "latency_ms", res.LatencyMs, "disabled", res.Disabled)
	return res, nil
}

// probe 发出检测请求，处理结果并记用量；耗时和模型由 Probe 填。
func (r *Relay) probe(ctx context.Context, lease *pool.Lease, req Request, tr *trace) ProbeResult {
	var res ProbeResult
	started := time.Now()
	cfg := r.config()
	up, payload, err := r.callAccount(ctx, cfg, lease, req)
	if err != nil {
		res.Kind, res.Message = r.transportFailure(ctx, lease.Account.ID, err), err.Error()
		return res
	}
	c := &call{try: 1, started: started, lease: lease, up: up, payload: payload}
	res.Status = up.Status
	if up.Status >= 200 && up.Status < 300 {
		r.pool.NoteSuccess(lease.Account.ID, 0)
		// 和正常请求一样经 Response.Close 记用量（成功的尝试耗时算到读完）。
		resp := &Response{Status: up.Status, Body: up.Body, relay: r, cfg: cfg, req: req, requestID: logx.RequestID(ctx), trace: tr, call: c}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		resp.Close()
		res.OK = true
		res.Reply = replyText(raw)
		res.usage = up.Usage
		return res
	}
	raw, _ := io.ReadAll(io.LimitReader(up.Body, errorBodyLimit))
	up.Body.Close()
	now := time.Now()
	p := cfg.policy
	ue := kiro.ClassifyError(up.Status, up.Header, raw, now)
	d := decide(ue, p, now)
	cooldown, _ := r.applyDecision(ctx, lease.Account, lease.Model, ue, d, p)
	tr.add(c.try, lease, started, up.Status, string(ue.Kind), ue.Message, cooldown)
	r.recordFailure(ctx, req, tr, c, ue)
	res.CooldownMs = cooldown.Milliseconds()
	res.Kind, res.Message, res.Disabled = string(ue.Kind), ue.Message, d.disable
	return res
}

// replyText 取 Messages 响应里的正文（跳过思考），截到 probeReplyLen 个字符。
func replyText(raw []byte) string {
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range resp.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	text := []rune(strings.TrimSpace(b.String()))
	if len(text) > probeReplyLen {
		return string(text[:probeReplyLen]) + "…"
	}
	return string(text)
}
