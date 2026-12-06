package server

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// recheckConcurrency 是检测被停用账号是否恢复时同时检测的账号数。
const recheckConcurrency = 3

// 检测结果：unbanned 已恢复并启用，banned 仍被停用，failed 没检测成（没有可用的模型、额度用完、代理连不上、
// Key 失效等），账号保持停用。
const (
	recheckUnbanned = "unbanned"
	recheckBanned   = "banned"
	recheckFailed   = "failed"
)

type recheckResult struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	Result  string `json:"result"`
	Model   string `json:"model,omitempty"`
	Status  int    `json:"status,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message,omitempty"`
}

// adminRecheckBanned 检测所有被上游停用（suspended）的账号是否已恢复：每个账号用 Haiku 发一条测试消息（见 relay.Probe，
// 请求形态、代理、记用量都和账号检测一样），正常返回的启用（清掉停用原因），其余保持停用并返回原因；仍被停用的
// 不重复告警、不暂停号池（见 relay.disableAccount）。只有 2xx 算恢复，429 等确认不了的按没检测成处理。
// 每次检测都消耗少量真实 credit，只由管理端手动触发。
func (s *Service) adminRecheckBanned(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accounts, err := s.store.ListAccounts(ctx, s.enc)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var banned []*store.Account
	for _, a := range accounts {
		if a.Status == store.StatusDisabled && a.DisabledReason == relay.ReasonSuspended {
			banned = append(banned, a)
		}
	}
	results := make([]recheckResult, len(banned))
	var wg sync.WaitGroup
	sem := make(chan struct{}, recheckConcurrency)
	for i, a := range banned {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			results[i] = s.recheckAccount(ctx, a, clientIP(r), r.UserAgent())
		}()
	}
	wg.Wait()
	unbanned := 0
	for _, res := range results {
		if res.Result == recheckUnbanned {
			unbanned++
		}
	}
	if unbanned > 0 {
		s.reloadAccounts(ctx)
	}
	slog.InfoContext(ctx, "检测被停用的账号", "accounts", len(banned), "unbanned", unbanned)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// recheckAccount 检测一个被停用的账号，通过时启用它（号池由调用方统一重新加载）。
func (s *Service) recheckAccount(ctx context.Context, a *store.Account, ip, ua string) recheckResult {
	out := recheckResult{ID: a.ID, Email: a.Email, Result: recheckFailed}
	out.Model = recheckModelFor(kiro.UnmarshalModels(a.ModelsJSON))
	if out.Model == "" {
		out.Message = "模型目录里没有 Haiku 模型，先同步账号"
		return out
	}
	res, err := s.relay.Probe(ctx, a.ID, out.Model, relay.Request{ClientIP: ip, UserAgent: ua})
	if err != nil {
		out.Message = err.Error()
		return out
	}
	out.Status, out.Kind, out.Message = res.Status, res.Kind, res.Message
	switch {
	case res.OK:
		if err := s.store.SetAccountStatus(ctx, a.ID, store.StatusEnabled, ""); err != nil {
			out.Message = "检测通过，但启用失败：" + err.Error()
			return out
		}
		slog.InfoContext(ctx, "被停用的账号已恢复，已启用", "account_id", a.ID, "model", out.Model)
		out.Result, out.Message = recheckUnbanned, ""
	case res.Disabled == relay.ReasonSuspended:
		out.Result = recheckBanned
	case res.Disabled != "":
		// 如 Key 失效：账号已按新原因停用
		out.Message = res.Disabled
	}
	return out
}

// recheckModelFor 从账号的模型目录里选检测用的模型：Haiku（credit 倍率最低，和账号检测的默认一样），有多个时取
// 排序后的第一个；没有时返回空。
func recheckModelFor(catalog []kiro.ModelInfo) string {
	var ids []string
	for _, m := range catalog {
		if strings.HasPrefix(m.ID, "claude-haiku") {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	return ids[0]
}
