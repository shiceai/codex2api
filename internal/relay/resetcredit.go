package relay

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度重置卡：上游发给账号的卡，用一张就把账号的额度重置（见 upstream.ResetCrediter）。管理端列出账号的卡、手动用卡。

// ErrNoResetCredits 表示上游适配没有额度重置卡。
var ErrNoResetCredits = errors.New("relay: upstream has no reset credits")

// ErrResetBusy 表示这个账号正在用卡（同一个账号一次只用一张）。
var ErrResetBusy = errors.New("relay: a reset credit is being used for this account")

// resetCallTimeout 是用卡请求的上限（官方客户端等 10 秒）。超时后结果不确定，用同一个幂等键重发不会多扣卡。
const resetCallTimeout = 15 * time.Second

// SupportsResetCredits 报告上游适配有没有额度重置卡。
func (r *Relay) SupportsResetCredits() bool {
	_, ok := r.up.(upstream.ResetCrediter)
	return ok
}

// ResetCredits 经账号的出口列出它的额度重置卡，顺带把可用张数落库。上游拒绝时返回 *upstream.Failure。
func (r *Relay) ResetCredits(ctx context.Context, a *store.Account) ([]upstream.ResetCredit, int, error) {
	rc, ok := r.up.(upstream.ResetCrediter)
	if !ok {
		return nil, 0, ErrNoResetCredits
	}
	var credits []upstream.ResetCredit
	var available int
	err := r.withToken(ctx, a, func(hc *http.Client, acc upstream.Account, token string) error {
		var err error
		credits, available, err = rc.ResetCredits(ctx, hc, acc, token)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	if a.ResetCredits == nil || *a.ResetCredits != available {
		if err := r.store.SetAccountResetCredits(ctx, a.ID, available); err != nil {
			slog.WarnContext(ctx, "保存重置卡张数失败", "account_id", a.ID, "err", err)
		}
	}
	return credits, available, nil
}

// UseResetCredit 给账号用一张额度重置卡（creditID 为空时由上游挑），key 是幂等键（见 upstream.ResetCrediter）。
// 同一个账号同时只用一张，正在用时返回 ErrResetBusy。额度重置了（或这个键上次已经重置过）时刷新账号的额度、重新加载
// 号池并解除已经恢复的额度冷却；刷新失败只记日志。上游拒绝时返回 *upstream.Failure。
//
// 请求发出后不随调用方取消：上游可能已经扣了卡，等到结果才能刷新额度、记下结果。
func (r *Relay) UseResetCredit(ctx context.Context, a *store.Account, key, creditID string) (upstream.ResetOutcome, error) {
	rc, ok := r.up.(upstream.ResetCrediter)
	if !ok {
		return "", ErrNoResetCredits
	}
	if _, busy := r.resetting.LoadOrStore(a.ID, struct{}{}); busy {
		return "", ErrResetBusy
	}
	defer r.resetting.Delete(a.ID)
	ctx = context.WithoutCancel(ctx)
	log := slog.With("account_id", a.ID, "credit_id", creditID)
	var outcome upstream.ResetOutcome
	err := r.withToken(ctx, a, func(hc *http.Client, acc upstream.Account, token string) error {
		cctx, cancel := context.WithTimeout(ctx, resetCallTimeout)
		defer cancel()
		var err error
		outcome, err = rc.UseResetCredit(cctx, hc, acc, token, key, creditID)
		return err
	})
	if err != nil {
		log.WarnContext(ctx, "使用额度重置卡失败", "err", err)
		return "", err
	}
	log.InfoContext(ctx, "已使用额度重置卡", "outcome", outcome)
	if outcome == upstream.ResetDone || outcome == upstream.ResetAlreadyUsed {
		qctx, cancel := context.WithTimeout(ctx, quotaCallTimeout)
		defer cancel()
		if _, _, err := r.refreshAccount(qctx, a, upstream.PartQuota, false); err != nil {
			log.WarnContext(ctx, "用卡后刷新额度失败", "err", err)
		}
		r.reloadAndReconcile(qctx)
	}
	return outcome, nil
}

// withToken 经账号的出口取令牌后调用 call；上游拒绝了令牌（401）时强制刷新令牌再调一次（缓存的令牌可能已作废）。
func (r *Relay) withToken(ctx context.Context, a *store.Account, call func(hc *http.Client, acc upstream.Account, token string) error) error {
	acc := pool.UpstreamAccount(a)
	rt, err := r.Route(a.ProxyURL, acc)
	if err != nil {
		return err
	}
	tok, err := r.token(ctx, rt.Control, acc, false)
	if err != nil {
		return err
	}
	err = call(rt.Control, acc, tok)
	var f *upstream.Failure
	if !errors.As(err, &f) || f.Kind != upstream.KindUnauthorized {
		return err
	}
	if tok, err = r.token(ctx, rt.Control, acc, true); err != nil {
		return err
	}
	return call(rt.Control, acc, tok)
}
