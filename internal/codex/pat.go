package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Codex 的个人访问令牌（PAT）：at- 开头，直接当 access token 用，不能续期，令牌里也没有身份，导入时向 OpenAI 的
// 认证服务查身份和套餐。失效后要换新的再导入。请求形态照实抓（2026-12-13，离线，CLI 0.177.1 的 login --with-access-token
// 和 exec 启动时一样），响应字段照 CLI 源码（email 可以没有，其余必有）。
const (
	patPrefix   = "at-"
	whoamiPath  = "/api/accounts/v1/user-auth-credential/whoami"
	patMaxLen   = 4 << 10
	patRejected = "PAT 被拒绝（无效、过期或已撤销），请检查令牌"
)

// whoamiHeaderOrder 是查 PAT 身份的请求头顺序（全小写，实抓 2026-12-13）：带客户端身份，不带账号头。
var whoamiHeaderOrder = []string{"authorization", "originator", "user-agent", "accept", "accept-encoding", "host"}

// isPAT 判断令牌是不是 PAT。
func isPAT(token string) bool {
	return strings.HasPrefix(token, patPrefix) && len(token) > len(patPrefix) && len(token) <= patMaxLen &&
		strings.IndexFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// whoamiURL 是查 PAT 身份的地址：和换令牌同一个认证服务。
func (a *Adapter) whoamiURL() string {
	u, err := url.Parse(a.tokenEndpoint())
	if err != nil {
		return ""
	}
	u.Path, u.RawQuery, u.Fragment = whoamiPath, "", ""
	return u.String()
}

// patIdentity 向认证服务查 PAT 的身份，填进凭据：用户 ID、账号 ID、套餐必须有，邮箱可以没有。
func (a *Adapter) patIdentity(ctx context.Context, hc *http.Client, c *credential, p *clientProfile) error {
	req, err := http.NewRequestWithContext(outbound.WithHeaderOrder(ctx, whoamiHeaderOrder), http.MethodGet, a.whoamiURL(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	req.Header.Set("Originator", clientOriginator)
	req.Header.Set("User-Agent", p.userAgent(a.ClientVersion(), false))
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "zstd,gzip")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _, err := outbound.DecodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil {
		return err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		f := upstream.NewFailure(resp.StatusCode, upstream.KindUnauthorized, patRejected, nil)
		return &f
	case resp.StatusCode/100 != 2:
		f := upstream.NewFailure(resp.StatusCode, upstream.KindServerError, fmt.Sprintf("PAT 验证服务暂不可用（HTTP %d）", resp.StatusCode), nil)
		return &f
	}
	var who struct {
		Email     string `json:"email"`
		UserID    string `json:"chatgpt_user_id"`
		AccountID string `json:"chatgpt_account_id"`
		PlanType  string `json:"chatgpt_plan_type"`
	}
	valid := func(s string) bool { return s != "" && strings.IndexFunc(s, unicode.IsControl) < 0 }
	_ = json.Unmarshal(raw, &who) // 解析不了时字段为空，下面按身份信息不全处理
	who.UserID, who.AccountID, who.PlanType = strings.TrimSpace(who.UserID), strings.TrimSpace(who.AccountID), strings.TrimSpace(who.PlanType)
	if !valid(who.UserID) || !valid(who.AccountID) || !valid(who.PlanType) {
		f := upstream.NewFailure(http.StatusBadGateway, upstream.KindServerError, "PAT 验证服务返回的身份信息不全", nil)
		return &f
	}
	c.UserID, c.AccountID, c.PlanType = who.UserID, who.AccountID, strings.ToLower(who.PlanType)
	c.Email = strings.TrimSpace(who.Email)
	return nil
}
