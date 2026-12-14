package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度重置卡（见 relay.ResetCredits、relay.UseResetCredit）：账号详情里列出账号的卡、手动用卡。

// resetCreditView 是一张额度重置卡，时间是 Unix 毫秒，expires_at 为 0 表示不过期。
type resetCreditView struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Title       string `json:"title"`
	Description string `json:"description"`
	GrantedAt   int64  `json:"granted_at"`
	ExpiresAt   int64  `json:"expires_at"`
}

// resetListTimeout 是列卡（可能先刷新令牌）的总时限。
const resetListTimeout = 20 * time.Second

// adminResetCredits 列出账号的额度重置卡和可用张数（顺带记下张数）。
func (s *Service) adminResetCredits(w http.ResponseWriter, r *http.Request) {
	a, ok := s.resetAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), resetListTimeout)
	defer cancel()
	credits, available, err := s.relay.ResetCredits(ctx, a)
	if err != nil {
		slog.WarnContext(ctx, "列出额度重置卡失败", "account_id", a.ID, "err", err)
		resetError(w, err, false)
		return
	}
	views := make([]resetCreditView, 0, len(credits))
	for _, c := range credits {
		views = append(views, resetCreditView{ID: c.ID, Status: c.Status, Title: c.Title, Description: c.Description,
			GrantedAt: unixMilli(c.GrantedAt), ExpiresAt: unixMilli(c.ExpiresAt)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"credits": views, "available": available})
}

// adminUseResetCredit 给账号用一张额度重置卡：请求体 {"key","credit_id"}，key 是管理端生成的幂等键（结果没确认时
// 用同一个键重试，上游不会多扣卡），credit_id 为空时由上游挑。返回结果（upstream.ResetOutcome 的值）和用卡后的账号；
// 额度重置了的已经刷新过额度。
func (s *Service) adminUseResetCredit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key      string `json:"key"`
		CreditID string `json:"credit_id"`
	}
	if !decodeAdminJSON(w, r, 1<<12, &req) {
		return
	}
	if !validResetKey(req.Key) {
		adminError(w, http.StatusBadRequest, "key must be 8-64 letters, digits or hyphens")
		return
	}
	if len(req.CreditID) > 256 || strings.ContainsFunc(req.CreditID, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		adminError(w, http.StatusBadRequest, "invalid credit_id")
		return
	}
	a, ok := s.resetAccount(w, r)
	if !ok {
		return
	}
	outcome, err := s.relay.UseResetCredit(r.Context(), a, req.Key, req.CreditID)
	if err != nil {
		resetError(w, err, true)
		return
	}
	s.checkAccountAlerts(context.WithoutCancel(r.Context()))
	if fresh, err := s.store.GetAccount(r.Context(), s.enc, a.ID); err == nil {
		a = fresh
	}
	writeJSON(w, http.StatusOK, map[string]any{"outcome": outcome, "account": s.toAccountView(r.Context(), a)})
}

// resetAccount 读出路径里的账号；上游没有重置卡、账号不存在时已写回错误。
func (s *Service) resetAccount(w http.ResponseWriter, r *http.Request) (*store.Account, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return nil, false
	}
	if !s.relay.SupportsResetCredits() {
		resetError(w, relay.ErrNoResetCredits, false)
		return nil, false
	}
	a, err := s.store.GetAccount(r.Context(), s.enc, id)
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, "account not found")
		return nil, false
	}
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return a, true
}

// validResetKey 检查幂等键：8 到 64 个字母、数字或连字符（管理端用 UUID）。
func validResetKey(k string) bool {
	if len(k) < 8 || len(k) > 64 {
		return false
	}
	return !strings.ContainsFunc(k, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-')
	})
}

// resetError 把列卡、用卡的失败写成管理端直接显示的中文原因。use 为 true 时是用卡：没等到上游回复的，说明结果没确认、
// 可以重试。
func resetError(w http.ResponseWriter, err error, use bool) {
	var ue *upstream.Failure
	switch {
	case errors.Is(err, relay.ErrNoResetCredits):
		adminError(w, http.StatusBadRequest, "这个上游没有额度重置卡")
	case errors.Is(err, relay.ErrResetBusy):
		adminError(w, http.StatusConflict, "这个账号正在用重置卡，稍后再试")
	case errors.Is(err, context.DeadlineExceeded) && use:
		adminError(w, http.StatusGatewayTimeout, "上游没有及时回复，不确定用上没有；再用这张卡会重试这次请求，不会多扣")
	case errors.Is(err, context.DeadlineExceeded):
		adminError(w, http.StatusGatewayTimeout, "上游没有及时回复，稍后再试")
	case outbound.IsProxyError(err):
		adminError(w, http.StatusBadGateway, proxyFailure(err))
	case errors.As(err, &ue) && ue.Kind == upstream.KindUnauthorized:
		adminError(w, http.StatusBadGateway, "上游拒绝了账号的凭据，先同步或重新授权")
	case errors.As(err, &ue):
		msg := ue.Message
		if msg == "" {
			msg = http.StatusText(ue.Status)
		}
		adminError(w, http.StatusBadGateway, "上游返回 "+strconv.Itoa(ue.Status)+"："+msg)
	default:
		adminError(w, http.StatusBadGateway, "请求上游出错："+err.Error())
	}
}
