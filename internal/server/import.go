package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// importTimeout 是一次导入（核对凭据、取模型目录和额度）的上限。
const importTimeout = 60 * time.Second

// credentialMaxLen 是一份凭据的最大长度。
const credentialMaxLen = 64 << 10

// importResult 是一次导入的结果。
type importResult struct {
	Account accountView `json:"account"`
	// Created 为 false 表示这个账号已经导入过，换上了这次的凭据并重新同步。
	Created bool `json:"created"`
	// Reenabled 表示账号之前因凭据无效被自动停用，这次核对成功、重新启用了。
	Reenabled bool `json:"reenabled"`
}

// wrongAccountError 是重新授权时登录了另一个上游账号，got 是登录的那个账号的称呼。
type wrongAccountError struct{ got string }

func (e *wrongAccountError) Error() string {
	return "登录的是 " + e.got + "，不是要重新授权的这个账号，请换成这个账号登录"
}

// importCredential 用一份凭据添加账号：先交给上游适配核对（认出账号、取第一份快照），新账号建账号；已导入过的
// （同一个上游身份）换上这次的凭据并重新同步，沿用绑定的代理，因凭据无效被自动停用的同时重新启用，手动停用、
// 被上游停用的保持停用。proxy 是新账号要绑定的代理（nil 为直连），核对就经它出网（已导入过的账号也是）。
// target 非 nil 时是重新授权这个账号：凭据必须是同一个上游账号的，否则不改动、返回 *wrongAccountError。
func (s *Service) importCredential(ctx context.Context, raw string, proxy *store.Proxy, target *store.Account) (importResult, error) {
	proxyURL := ""
	if proxy != nil {
		proxyURL = proxy.URL
	}
	// 出网身份（TLS 指纹和请求头）用这个账号的画像：重新授权时是目标账号的，新账号是默认的。
	var acc upstream.Account
	if target != nil {
		acc.Settings = target.UpstreamSettings
	}
	rt, err := s.relay.Route(proxyURL, acc)
	if err != nil {
		return importResult{}, err
	}
	imp, err := s.relay.Upstream().Import(ctx, rt.Control, raw, acc.Settings)
	if err != nil {
		return importResult{}, err
	}
	if target != nil && imp.Identity != target.Identity {
		return importResult{}, &wrongAccountError{got: imp.Hint}
	}
	existing, err := s.store.GetAccountByIdentity(ctx, s.enc, imp.Identity)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return importResult{}, err
	}
	rec := relay.SnapshotRecord(imp.Snapshot)
	if err := s.store.SaveModelNatives(ctx, rec.Natives); err != nil {
		return importResult{}, err
	}
	out := importResult{}
	var id int64
	if existing == nil {
		a := &store.Account{Identity: imp.Identity, Credential: imp.Credential, CredentialHint: imp.Hint,
			Email: rec.Email, Plan: rec.Plan, Tier: rec.Tier, PlanExpiresAt: rec.PlanExpiresAt, ModelsJSON: rec.ModelsJSON, ModelsTag: rec.ModelsTag, QuotaJSON: rec.QuotaJSON,
			ResetCredits: rec.ResetCredits, CreditsJSON: rec.CreditsJSON, SyncedAt: time.Now().UnixMilli(), Status: store.StatusEnabled}
		if proxy != nil {
			a.ProxyID = proxy.ID
		}
		if err := s.store.CreateAccount(ctx, s.enc, a); err != nil {
			return importResult{}, err
		}
		id, out.Created = a.ID, true
		slog.InfoContext(ctx, "已导入账号", "account_id", a.ID, "account", imp.Hint)
	} else {
		id = existing.ID
		if err := s.store.UpdateAccountCredential(ctx, s.enc, id, imp.Credential, imp.Hint); err != nil {
			return importResult{}, err
		}
		if err := s.store.UpdateAccountSnapshot(ctx, id, rec, true); err != nil {
			return importResult{}, err
		}
		if existing.Status == store.StatusDisabled && existing.DisabledReason == relay.ReasonUnauthorized {
			if err := s.store.SetAccountStatus(ctx, id, store.StatusEnabled, ""); err != nil {
				return importResult{}, err
			}
			out.Reenabled = true
		}
		slog.InfoContext(ctx, "账号已导入过，换上新凭据并重新同步", "account_id", id, "account", imp.Hint, "reenabled", out.Reenabled)
	}
	s.reloadAccounts(ctx)
	saved, err := s.store.GetAccount(ctx, s.enc, id)
	if err != nil {
		return importResult{}, err
	}
	out.Account = s.toAccountView(ctx, saved)
	return out, nil
}

// importProxy 取凭据里给账号指定的代理（适配实现 upstream.ProxySpecifier 时）：specified 为 false 表示没指定，
// 用管理端选的；指定了直连时 proxy 为 nil。代理列表里已有同一地址的用它（停用的报错，不悄悄换成直连），没有的添加。
func (s *Service) importProxy(ctx context.Context, raw string) (proxy *store.Proxy, specified bool, err error) {
	ps, ok := s.relay.Upstream().(upstream.ProxySpecifier)
	if !ok {
		return nil, false, nil
	}
	u, specified, err := ps.ImportProxy(raw)
	if err != nil || !specified || u == "" {
		return nil, specified, err
	}
	norm, err := normalizeProxy(u, "http")
	if err != nil {
		return nil, true, fmt.Errorf("账号指定的代理地址不对：%v", err)
	}
	s.importProxyMu.Lock()
	defer s.importProxyMu.Unlock()
	list, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		return nil, true, err
	}
	for _, p := range list {
		if p.URL != norm {
			continue
		}
		if p.Status != store.StatusEnabled {
			return nil, true, fmt.Errorf("账号指定的代理 %s 已停用，先在代理页启用", p.Name)
		}
		return p, true, nil
	}
	pu, _ := url.Parse(norm)
	p := &store.Proxy{Name: pu.Host, URL: norm}
	if err := s.store.CreateProxy(ctx, s.enc, p); err != nil {
		return nil, true, err
	}
	slog.InfoContext(ctx, "导入账号时添加了它指定的代理", "proxy_id", p.ID, "proxy", p.Name)
	return p, true, nil
}

// importError 把导入失败写成管理端能直接显示的中文说明。
func importError(w http.ResponseWriter, err error) {
	var f *upstream.Failure
	var wrong *wrongAccountError
	switch {
	case errors.As(err, &wrong):
		adminError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, upstream.ErrInvalidCredential):
		adminError(w, http.StatusBadRequest, err.Error())
	case errors.As(err, &f) && f.Kind == upstream.KindUnauthorized:
		adminError(w, http.StatusBadRequest, relay.ReasonUnauthorized)
	case errors.As(err, &f) && f.Kind == upstream.KindTOSViolation:
		adminError(w, http.StatusBadRequest, "账号已被上游停用")
	case errors.Is(err, store.ErrConflict):
		adminError(w, http.StatusConflict, "同一个账号正在导入，请稍后再试")
	case outbound.IsProxyError(err):
		adminError(w, http.StatusBadGateway, proxyFailure(err))
	case errors.Is(err, context.DeadlineExceeded):
		adminError(w, http.StatusGatewayTimeout, "上游没有及时响应，稍后再试")
	case errors.As(err, &f):
		msg := f.Message
		if msg == "" {
			msg = http.StatusText(f.Status)
		}
		adminError(w, http.StatusBadGateway, "上游返回错误："+msg)
	default:
		adminError(w, http.StatusBadGateway, "请求上游出错："+err.Error())
	}
}

type importAccountRequest struct {
	// Credential 是要导入的凭据，格式由上游定（管理端多份时拆开逐个导入）。
	Credential string `json:"credential"`
	// Proxy 是新账号要绑定的代理，不传为直连。
	Proxy *proxyChoice `json:"proxy"`
}

// adminImportAccount 用一份凭据添加账号，账号已导入过时换上新凭据并重新同步。
func (s *Service) adminImportAccount(w http.ResponseWriter, r *http.Request) {
	var req importAccountRequest
	if !decodeAdminJSON(w, r, credentialMaxLen+1<<12, &req) {
		return
	}
	raw := strings.TrimSpace(req.Credential)
	switch {
	case raw == "":
		adminError(w, http.StatusBadRequest, "请填写凭据")
		return
	case len(raw) > credentialMaxLen:
		adminError(w, http.StatusBadRequest, fmt.Sprintf("凭据太长（超过 %d KiB）", credentialMaxLen>>10))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), importTimeout)
	defer cancel()
	proxy, specified, err := s.importProxy(ctx, raw)
	if err == nil && !specified {
		proxy, err = s.resolveProxyChoice(ctx, req.Proxy)
	}
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.importCredential(ctx, raw, proxy, nil)
	if err != nil {
		slog.WarnContext(ctx, "导入账号失败", "err", err)
		importError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
