package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 账号检测：用指定账号发一条测试消息，看它现在能不能正常生成。
const (
	probePrompt   = "Hi"
	probeTimeout  = 60 * time.Second
	probeReplyLen = 200
	// ProbeKeyID 是账号检测（含检测封禁）记进用量时的 API Key ID：真实的 Key 从 1 开始，不大于 0 的是管理端发起的请求，
	// 概览的统计不算它们。
	ProbeKeyID = 0
	// QuizKeyID 是降智检测记进用量时的 API Key ID（见 ProbeKeyID）。
	QuizKeyID = -1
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

	// final 是成功时上游的最终响应对象，usage 是它的用量，served 是上游报的实际模型（降智检测用）。
	final  []byte
	usage  *upstream.Usage
	served string
}

// probeBody 是检测用的 Responses 请求体：一句用户消息。
func probeBody(model string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"model": model,
		"input": []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": probePrompt}}}},
	})
	return raw
}

// Probe 用指定账号发一条测试消息（非流式），model 是账号目录里的模型 ID，req 带管理端调用方（ClientIP、UserAgent）。
// 和正常请求走同一条调用路径（callAccount），请求形态完全一样，结果也一样生效：限流、额度耗尽冷却，账号被封、
// 凭据失效停用。拿到上游响应的检测记进用量（API Key 为 ProbeKeyID），和正常请求一样；连接失败的不记（正常请求也不记）。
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
	req.Body, req.Model, req.Stream, req.APIKeyID = probeBody(model), model, false, ProbeKeyID
	res := r.probeWith(ctx, account, model, req, probeTimeout)
	slog.InfoContext(ctx, "账号检测", "account_id", accountID, "model", model, "ok", res.OK, "status", res.Status,
		"kind", res.Kind, "latency_ms", res.LatencyMs, "disabled", res.Disabled)
	return res, nil
}

// probeWith 用账号发一次检测请求（req 已填好请求体、模型、不流式和 ProbeKeyID），最多等 timeout；不选号、不占并发名额、
// 不看冷却。填上模型和耗时。
func (r *Relay) probeWith(ctx context.Context, account *pool.Account, model string, req Request, timeout time.Duration) ProbeResult {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res := r.probe(ctx, pool.DetachedLease(account, model), req, &trace{start: start}, false)
	res.Model = model
	res.LatencyMs = time.Since(start).Milliseconds()
	return res
}

// probe 发出检测请求，处理结果并记用量；耗时和模型由 probeWith 填。reauthed 表示已经因上游拒绝访问令牌强制刷新过。
func (r *Relay) probe(ctx context.Context, lease *pool.Lease, req Request, tr *trace, reauthed bool) ProbeResult {
	var res ProbeResult
	started := time.Now()
	cfg := r.config()
	up, err := r.callAccount(ctx, cfg, lease, req)
	if err != nil {
		var tf *upstream.Failure
		if errors.As(err, &tf) {
			// 取令牌时上游拒绝（凭据失效等）：和生成请求一样处理账号。
			d := decide(*tf, cfg.policy, time.Now())
			cooldown, _ := r.applyDecision(ctx, lease.Account, lease.Model, *tf, d, cfg.policy, false)
			res.Status, res.CooldownMs = tf.Status, cooldown.Milliseconds()
			res.Kind, res.Message, res.Disabled = string(tf.Kind), tf.Message, d.disable
			return res
		}
		res.Kind, res.Message = r.transportFailure(ctx, lease.Account.ID, err), err.Error()
		return res
	}
	c := &call{try: 1, started: started, lease: lease, up: up}
	res.Status = up.Status
	var ue upstream.Failure
	if up.Stream != nil {
		final, err := upstream.Collect(up.Stream)
		var se *upstream.StreamError
		switch {
		case err == nil:
			r.pool.NoteSuccess(lease.Account.ID, 0)
			// 和正常请求一样经 Response.Close 记用量。
			resp := &Response{Status: up.Status, Body: bytes.NewReader(final), relay: r, cfg: cfg, req: req,
				requestID: logx.RequestID(ctx), trace: tr, call: c}
			resp.Close()
			res.OK = true
			res.Reply = replyText(final)
			res.final, res.usage, res.served = final, up.Stream.Usage(), up.ServedModel
			return res
		case errors.As(err, &se):
			up.Body.Close()
			ue = se.Failure
		default:
			up.Body.Close()
			res.Kind, res.Message = r.transportFailure(ctx, lease.Account.ID, err), err.Error()
			return res
		}
	} else {
		raw, _ := io.ReadAll(io.LimitReader(up.Body, errorBodyLimit))
		up.Body.Close()
		ue = r.up.Classify(up.Status, up.Header, raw, time.Now())
	}
	if ue.Kind == upstream.KindUnauthorized && !reauthed {
		// 上游拒绝了访问令牌：先强制刷新一次再检测，刷新也被拒才按凭据失效处理。
		rerr := r.forceToken(ctx, lease.Account)
		if rerr == nil {
			return r.probe(ctx, lease, req, tr, true)
		}
		var rf *upstream.Failure
		if errors.As(rerr, &rf) {
			ue = *rf
		}
	}
	now := time.Now()
	p := cfg.policy
	d := decide(ue, p, now)
	cooldown, _ := r.applyDecision(ctx, lease.Account, lease.Model, ue, d, p, false)
	tr.add(c.try, lease, started, ue.Status, string(ue.Kind), ue.Message, cooldown)
	r.recordFailure(ctx, req, tr, c, ue)
	res.Status = ue.Status
	res.CooldownMs = cooldown.Milliseconds()
	res.Kind, res.Message, res.Disabled = string(ue.Kind), ue.Message, d.disable
	return res
}

// replyText 取 Responses 响应对象里的正文（output 里 message 的 output_text，跳过思考），截到 probeReplyLen 个字符。
func replyText(raw []byte) string {
	var resp struct {
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return ""
	}
	var b strings.Builder
	for _, o := range resp.Output {
		if o.Type != "message" {
			continue
		}
		for _, c := range o.Content {
			if c.Type == "output_text" {
				b.WriteString(c.Text)
			}
		}
	}
	text := []rune(strings.TrimSpace(b.String()))
	if len(text) > probeReplyLen {
		return string(text[:probeReplyLen]) + "…"
	}
	return string(text)
}
