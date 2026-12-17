package codex

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 付费点数：套餐额度用完后，上游改扣账号的点数接着服务（官方客户端把"有点数或不限量"当作还能用）。点数在额度接口
// （/wham/usage 的 credits、spend_control、rate_limit_reached_type）和生成请求的响应头里都有，头名在真实账号的响应里
// 核对过：
//
//	x-codex-credits-has-credits: false（HTTP 的写成 False）
//	x-codex-credits-unlimited: false
//	x-codex-credits-balance: 0
//	x-codex-allowed: true、x-codex-limit-reached: false（套餐额度让不让用、用没用完；只在 WebSocket 的
//	codex.rate_limits 事件里有，换成头见 rateLimitHeaders，HTTP 的响应头里没有）
//	x-codex-active-limit: codex（这次计哪组额度）
//
// 套餐额度不让用、用完了而请求照样成功，就是扣点数放行的。

var _ upstream.CreditReporter = (*Adapter)(nil)

// usageCredits 是额度接口里的 credits。balance 照 CLI 是字符串（可能为 null），数字也认。
type usageCredits struct {
	HasCredits          bool            `json:"has_credits"`
	Unlimited           bool            `json:"unlimited"`
	Balance             json.RawMessage `json:"balance"`
	OverageLimitReached bool            `json:"overage_limit_reached"`
}

// credits 是额度接口报的点数，没报时为 nil。点数能用：有点数或不限量，没到超额上限、消费上限，也没有别的受限原因
// （rate_limit_reached_type 是 rate_limit_reached 之外的，如工作区的点数用完）。
func (u *usageResponse) credits() *upstream.Credits {
	if u.Credits == nil {
		return nil
	}
	c := &upstream.Credits{Unlimited: u.Credits.Unlimited, Balance: balanceText(u.Credits.Balance)}
	c.Usable = (u.Credits.HasCredits || u.Credits.Unlimited) && !u.Credits.OverageLimitReached &&
		(u.SpendControl == nil || !u.SpendControl.Reached) && creditsAllowedBy(reachedType(u.RateLimitReachedType))
	return c
}

// balanceText 取余额的十进制文本：字符串原样（去掉首尾空白），数字取原文，其他为空。
func balanceText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// reachedType 取受限原因：字符串，或对象的 type。
func reachedType(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var v struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &v) == nil {
		return strings.TrimSpace(v.Type)
	}
	return ""
}

// creditsAllowedBy 报告这个受限原因下点数还能不能用：没受限或只是套餐额度用完（rate_limit_reached）时能用，工作区的点数
// 用完、额度用完等别的原因不能。
func creditsAllowedBy(reached string) bool {
	return reached == "" || reached == "rate_limit_reached"
}

// CreditsFromHeader 从生成请求的响应头取点数（见文件头），没有点数的头时 credits 为 nil。paid：套餐额度不让用、用完了，
// 而账号有点数或不限量（请求成功时就是扣点数放行的）。
func (a *Adapter) CreditsFromHeader(h http.Header) (*upstream.Credits, bool) {
	has, okHas := headerBool(h, "x-codex-credits-has-credits")
	unlimited, okUnlimited := headerBool(h, "x-codex-credits-unlimited")
	if !okHas && !okUnlimited {
		return nil, false
	}
	c := &upstream.Credits{Unlimited: unlimited, Balance: strings.TrimSpace(h.Get("x-codex-credits-balance"))}
	c.Usable = (has || unlimited) && creditsAllowedBy(strings.TrimSpace(h.Get("x-codex-rate-limit-reached-type")))
	active := strings.ToLower(strings.TrimSpace(h.Get("x-codex-active-limit")))
	if active == "" {
		active = "codex"
	}
	prefix := "x-" + strings.ReplaceAll(active, "_", "-")
	allowed, okAllowed := headerBool(h, prefix+"-allowed")
	reached, okReached := headerBool(h, prefix+"-limit-reached")
	return c, (has || unlimited) && okAllowed && okReached && !allowed && reached
}

// headerBool 读布尔值的头，不分大小写（HTTP 的响应头写成 True、False）；没有或认不出时 ok 为 false。
func headerBool(h http.Header, name string) (v, ok bool) {
	b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(h.Get(name))))
	return b, err == nil
}
