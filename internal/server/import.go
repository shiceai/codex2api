package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// importTimeout 是一次导入（查额度、取模型目录）的上限。
const importTimeout = 60 * time.Second

// apiKeyMaxLen 是 API Key 的最大长度，防止把整段文本当成 Key。
const apiKeyMaxLen = 512

// importResult 是一次导入的结果。
type importResult struct {
	Account accountView `json:"account"`
	// Created 为 false 表示这个 Key 已经导入过，重新同步了。
	Created bool `json:"created"`
	// Reenabled 表示账号之前因 Key 无效被自动停用，这次查额度成功、重新启用了。
	Reenabled bool `json:"reenabled"`
}

// importKey 用一个 Kiro API Key 添加账号：先查额度和模型目录确认能用（确认区域、拿到邮箱和订阅），
// 新 Key 建账号；已导入过的（同一个 machineId）重新同步，沿用绑定的代理，因 Key 无效被自动停用的同时重新启用，
// 手动停用、被上游停用的保持停用。proxy 是新账号要绑定的代理（nil 为直连），查额度就经它出网。
func (s *Service) importKey(ctx context.Context, key string, proxy *store.Proxy) (importResult, error) {
	a := &store.Account{APIKey: key, MachineID: kiro.MachineID(key), Status: store.StatusEnabled}
	existing, err := s.store.GetAccountByMachineID(ctx, s.enc, a.MachineID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return importResult{}, err
	}
	if existing != nil {
		a = existing
	} else if proxy != nil {
		a.ProxyID, a.ProxyURL = proxy.ID, proxy.URL
	}
	if err := s.fetchAccountInfo(ctx, a); err != nil {
		return importResult{}, err
	}
	out := importResult{}
	if existing == nil {
		if err := s.store.CreateAccount(ctx, s.enc, a); err != nil {
			return importResult{}, err
		}
		out.Created = true
		slog.InfoContext(ctx, "已导入账号", "account_id", a.ID, "key", kiro.MaskKey(key), "region", a.Region)
	} else {
		if err := s.store.UpdateAccountSync(ctx, a); err != nil {
			return importResult{}, err
		}
		if a.Status == store.StatusDisabled && a.DisabledReason == relay.ReasonInvalidKey {
			if err := s.store.SetAccountStatus(ctx, a.ID, store.StatusEnabled, ""); err != nil {
				return importResult{}, err
			}
			out.Reenabled = true
		}
		slog.InfoContext(ctx, "账号已导入过，重新同步", "account_id", a.ID, "key", kiro.MaskKey(key), "reenabled", out.Reenabled)
	}
	s.reloadAccounts(ctx)
	saved, err := s.store.GetAccount(ctx, s.enc, a.ID)
	if err != nil {
		return importResult{}, err
	}
	out.Account = s.toAccountView(ctx, saved)
	return out, nil
}

// importError 把导入失败写成管理端能直接显示的中文说明。
func importError(w http.ResponseWriter, err error) {
	var ue *kiro.UpstreamError
	switch {
	case errors.As(err, &ue) && ue.Kind == kiro.KindUnauthorized:
		adminError(w, http.StatusBadRequest, "API Key 无效或已失效")
	case errors.As(err, &ue) && ue.Kind == kiro.KindTOSViolation:
		adminError(w, http.StatusBadRequest, "账号已被上游停用")
	case errors.Is(err, store.ErrConflict):
		adminError(w, http.StatusConflict, "同一个 Key 正在导入，请稍后再试")
	case outbound.IsProxyError(err):
		adminError(w, http.StatusBadGateway, proxyFailure(err))
	case errors.Is(err, context.DeadlineExceeded):
		adminError(w, http.StatusGatewayTimeout, "上游没有及时响应，稍后再试")
	case errors.As(err, &ue):
		msg := ue.Message
		if msg == "" {
			msg = http.StatusText(ue.Status)
		}
		adminError(w, http.StatusBadGateway, "上游返回错误："+msg)
	default:
		adminError(w, http.StatusBadGateway, "请求上游出错："+err.Error())
	}
}

type importAccountRequest struct {
	// APIKey 是 Kiro API Key（ksk_ 开头）。
	APIKey string `json:"api_key"`
	// Proxy 是新账号要绑定的代理，不传为直连。
	Proxy *proxyChoice `json:"proxy"`
}

// validAPIKey 粗查 Key 的形态：非空、不太长、不含空白和控制字符（多行粘贴由管理端拆开逐个导入）。
func validAPIKey(key string) bool {
	if key == "" || len(key) > apiKeyMaxLen {
		return false
	}
	return strings.IndexFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// adminImportAccount 用一个 Kiro API Key 添加账号，Key 已导入过时重新同步。
func (s *Service) adminImportAccount(w http.ResponseWriter, r *http.Request) {
	var req importAccountRequest
	if !decodeAdminJSON(w, r, 1<<12, &req) {
		return
	}
	key := strings.TrimSpace(req.APIKey)
	if !validAPIKey(key) {
		adminError(w, http.StatusBadRequest, "API Key 格式不对")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), importTimeout)
	defer cancel()
	proxy, err := s.resolveProxyChoice(ctx, req.Proxy)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.importKey(ctx, key, proxy)
	if err != nil {
		slog.WarnContext(ctx, "导入账号失败", "key", kiro.MaskKey(key), "err", err)
		importError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
