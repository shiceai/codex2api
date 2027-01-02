package relay

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

const (
	// tokenMargin 是缓存的访问令牌离过期不到这么久时，重新向适配要（适配决定要不要刷新）。适配给了 RenewAt 的按它。
	tokenMargin = 5 * time.Minute
	// tokenTimeout 是一次取令牌（可能向上游刷新）的上限。取令牌不随请求取消：刷新请求发出去后上游已经轮换了
	// 凭据，中途丢掉响应会让账号只剩作废的旧凭据。
	tokenTimeout = 30 * time.Second
)

// tokenCache 是各账号的访问令牌缓存和刷新后的最新凭据。热路径上取令牌不读库、不调上游。
type tokenCache struct {
	mu sync.Mutex
	m  map[int64]*tokenEntry
}

type tokenEntry struct {
	// mu 串行化同一个账号的取令牌：令牌轮换时并发刷新会让上游判定凭据被重复使用。
	mu sync.Mutex
	// base 是建缓存时号池里的凭据，credential 是最新的凭据（刷新轮换后是新的，已落库）。号池里的凭据和两者都不同时
	// 说明账号重新导入过，缓存作废。
	base       string
	credential string
	access     string
	renew      time.Time // 在此之前用缓存的，零值时一直用
}

func newTokenCache() *tokenCache {
	return &tokenCache{m: make(map[int64]*tokenEntry)}
}

func (c *tokenCache) entry(id int64) *tokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[id]
	if e == nil {
		e = &tokenEntry{}
		c.m[id] = e
	}
	return e
}

// token 返回账号调用上游用的访问令牌：缓存的还能用时直接给，否则（或 force，上游拒绝了缓存的令牌）经适配取，
// 适配刷新后凭据轮换时把新凭据落库。上游拒绝时返回 *upstream.Failure；提前续期失败、原来的令牌还能用时照常用，只告警。
func (r *Relay) token(ctx context.Context, hc *http.Client, acc upstream.Account, force bool) (string, error) {
	e := r.tokens.entry(acc.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if acc.Credential != e.base && acc.Credential != e.credential {
		e.base, e.credential, e.access, e.renew = acc.Credential, acc.Credential, "", time.Time{}
	}
	if !force && e.access != "" && (e.renew.IsZero() || time.Now().Before(e.renew)) {
		return e.access, nil
	}
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
	defer cancel()
	acc.Credential = e.credential
	tok, err := r.up.Token(tctx, hc, acc, force)
	if err != nil {
		e.access = ""
		return "", err
	}
	if tok.Credential != "" && tok.Credential != e.credential {
		if err := r.store.SetAccountCredential(tctx, r.enc, acc.ID, tok.Credential); err != nil {
			slog.ErrorContext(ctx, "保存刷新后的凭据失败，重启后账号可能要重新导入", "account_id", acc.ID, "err", err)
		} else {
			slog.InfoContext(ctx, "账号令牌已刷新", "account_id", acc.ID, "force", force)
		}
		e.credential = tok.Credential
	}
	e.access, e.renew = tok.Access, tok.RenewAt
	if e.renew.IsZero() && !tok.Expires.IsZero() {
		e.renew = tok.Expires.Add(-tokenMargin)
	}
	if tok.RenewErr != nil {
		slog.WarnContext(ctx, "账号令牌提前续期失败，到期前照常使用", "account_id", acc.ID, "expires", tok.Expires, "retry_at", e.renew, "err", tok.RenewErr)
		r.emit(Event{Type: EventTokenRenewFailed, AccountID: acc.ID, Until: tok.Expires, Err: tok.RenewErr})
	}
	return tok.Access, nil
}

// forceToken 强制刷新账号的访问令牌（上游拒绝了缓存的令牌时用）。上游拒绝刷新时返回 *upstream.Failure。
func (r *Relay) forceToken(ctx context.Context, a *pool.Account) error {
	acc := a.Upstream()
	rt, err := r.Route(a.ProxyURL, acc)
	if err != nil {
		return err
	}
	_, err = r.token(ctx, rt.Control, acc, true)
	return err
}
