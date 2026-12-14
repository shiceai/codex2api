package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度重置卡：ChatGPT 给账号发的卡，用一张把 Codex 额度重置。官方 CLI 的 /usage 菜单里手动用（0.177.1 起），额度接口
// 报可用张数（rate_limit_reset_credits.available_count）。请求形态照离线实抓（2026-12-13，app-server 0.177.1 查卡、
// 用卡，抓包工具回假应答）：请求头同额度请求，用卡另带 content-type，请求体是紧凑 JSON、不压缩。应答格式照 CLI 源码
// （codex-rs/backend-client，tag rust-v0.177.1）：查卡的应答用真号核对过（2026-12-13），用卡的未实抓核对。

const (
	resetCreditsPath = "/wham/rate-limit-reset-credits"
	resetConsumePath = "/wham/rate-limit-reset-credits/consume"
)

// resetConsumeHeaderOrder 是用卡请求的请求头顺序（全小写，实抓）。查卡的同额度请求（usageHeaderOrder）。
var resetConsumeHeaderOrder = []string{"user-agent", "authorization", "chatgpt-account-id", "content-type", "accept", "accept-encoding",
	"host", "content-length"}

var _ upstream.ResetCrediter = (*Adapter)(nil)

// resetCreditsResponse 是查卡的应答：{"credits":[{id, reset_type, status, granted_at, expires_at, title, description}],
// "available_count":n}，时间是 RFC 3339，expires_at、title、description 可以为 null。reset_type 现在只有
// codex_rate_limits（重置 Codex 额度），status 是 available、redeeming、redeemed。
type resetCreditsResponse struct {
	Credits []struct {
		ID          string  `json:"id"`
		ResetType   string  `json:"reset_type"`
		Status      string  `json:"status"`
		GrantedAt   string  `json:"granted_at"`
		ExpiresAt   *string `json:"expires_at"`
		Title       *string `json:"title"`
		Description *string `json:"description"`
	} `json:"credits"`
	AvailableCount int `json:"available_count"`
}

// ResetCredits 查账号的额度重置卡。时间认不出的当没有（发放时间为零值、到期时间当不过期）。
func (a *Adapter) ResetCredits(ctx context.Context, hc *http.Client, acc upstream.Account, token string) ([]upstream.ResetCredit, int, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return nil, 0, err
	}
	c.AccessToken = token
	var out resetCreditsResponse
	if _, err := a.getJSON(outbound.WithHeaderOrder(ctx, usageHeaderOrder), hc, a.backendURL(resetCreditsPath), func(h http.Header) {
		a.accountHeaders(h, c, a.profileFor(acc))
		h.Set("Accept", "*/*")                // 实抓
		h.Set("Accept-Encoding", "zstd,gzip") // 实抓
	}, &out); err != nil {
		return nil, 0, err
	}
	credits := make([]upstream.ResetCredit, 0, len(out.Credits))
	for _, rc := range out.Credits {
		credit := upstream.ResetCredit{ID: rc.ID, Status: rc.Status, Title: deref(rc.Title), Description: deref(rc.Description),
			GrantedAt: rfc3339(rc.GrantedAt)}
		if rc.ExpiresAt != nil {
			credit.ExpiresAt = rfc3339(*rc.ExpiresAt)
		}
		credits = append(credits, credit)
	}
	return credits, out.AvailableCount, nil
}

// consumeRequest 是用卡的请求体：字段顺序同 CLI 的结构体，没指定卡时不带 credit_id。
type consumeRequest struct {
	RedeemRequestID string `json:"redeem_request_id"`
	CreditID        string `json:"credit_id,omitempty"`
}

// UseResetCredit 用一张额度重置卡。应答是 {"code":"reset|nothing_to_reset|no_credit|already_redeemed","windows_reset":n}，
// code 认不出时返回错误（不知道用没用上）。
func (a *Adapter) UseResetCredit(ctx context.Context, hc *http.Client, acc upstream.Account, token, key, creditID string) (upstream.ResetOutcome, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return "", err
	}
	c.AccessToken = token
	body, _ := json.Marshal(consumeRequest{RedeemRequestID: key, CreditID: creditID})
	p := a.profileFor(acc)
	resp, err := outbound.Post(outbound.WithHeaderOrder(ctx, resetConsumeHeaderOrder), hc, a.backendURL(resetConsumePath), body, func(h http.Header) {
		a.accountHeaders(h, c, p)
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "*/*")
		h.Set("Accept-Encoding", "zstd,gzip")
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	dec, _, err := outbound.DecodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil {
		return "", err
	}
	defer dec.Close()
	raw, err := io.ReadAll(io.LimitReader(dec, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		f := a.Classify(resp.StatusCode, resp.Header, raw, a.clock())
		return "", &f
	}
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("codex: decode reset credit response: %w", err)
	}
	switch o := upstream.ResetOutcome(out.Code); o {
	case upstream.ResetDone, upstream.ResetNothing, upstream.ResetNoCredit, upstream.ResetAlreadyUsed:
		return o, nil
	}
	return "", fmt.Errorf("codex: unknown reset credit result %q", out.Code)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// rfc3339 解析 RFC 3339 时间，认不出时为零值。
func rfc3339(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
