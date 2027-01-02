package codex

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/shiceai/codex2api/internal/upstream"
)

// credential 是存库的凭据（JSON，通用层加密）：三个令牌，加上从令牌里认出的身份和这个账号的安装身份。
type credential struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	// AccountID 是 ChatGPT 账号（工作区）ID，发请求时放 chatgpt-account-id 头；UserID 是用户 ID。同一个团队工作区
	// 的成员 AccountID 相同，身份按两者合起来认。
	AccountID string `json:"account_id"`
	UserID    string `json:"user_id,omitempty"`
	Email     string `json:"email,omitempty"`
	// PlanType 是令牌里的套餐（如 plus、pro），额度接口给了更新的以那边为准。
	PlanType string `json:"plan_type,omitempty"`
	// InstallationID 是这个账号的安装身份（导入时生成，之后不变），官方 CLI 每个安装一份。
	InstallationID string `json:"installation_id"`
	// RefreshedAt 是最近一次刷新令牌的时间（Unix 毫秒），没刷新过为 0。
	RefreshedAt int64 `json:"refreshed_at,omitempty"`
}

func parseCredential(raw string) (*credential, error) {
	var c credential
	if err := json.Unmarshal([]byte(raw), &c); err != nil || (c.AccessToken == "" && c.RefreshToken == "") {
		return nil, fmt.Errorf("codex: stored credential is invalid")
	}
	return &c, nil
}

func (c *credential) encode() string {
	raw, _ := json.Marshal(c)
	return string(raw)
}

// identity 是账号在上游的身份：账号 ID 加用户 ID。
func (c *credential) identity() string {
	if c.UserID == "" {
		return c.AccountID
	}
	return c.AccountID + "/" + c.UserID
}

// hint 是界面和日志里的称呼：打码的邮箱，没有邮箱时用账号 ID 的前 8 位。
func (c *credential) hint() string {
	if at := strings.IndexByte(c.Email, '@'); at > 0 {
		return c.Email[:1] + "***" + c.Email[at:]
	}
	return "acct " + c.AccountID[:min(len(c.AccountID), 8)]
}

// applyClaims 用令牌里的声明补上身份：id token 优先，其次 access token（两者都带账号信息）。已有的值不被空值覆盖。
func (c *credential) applyClaims() {
	for _, tok := range []string{c.AccessToken, c.IDToken} { // 后面的覆盖前面的
		cl, ok := parseClaims(tok)
		if !ok {
			continue
		}
		set := func(dst *string, v string) {
			if v = strings.TrimSpace(v); v != "" {
				*dst = v
			}
		}
		set(&c.Email, cl.email())
		set(&c.AccountID, cl.Auth.AccountID)
		set(&c.UserID, cl.userID())
		set(&c.PlanType, strings.ToLower(cl.Auth.PlanType))
	}
}

// planExpires 是令牌声明里的订阅到期时间，没有时为零值（通用层留着上次的）。令牌刷新后才更新，自动续费的要等下次刷新。
func (c *credential) planExpires() time.Time {
	var out time.Time
	for _, tok := range []string{c.AccessToken, c.IDToken} { // 同 applyClaims，后面的优先
		if cl, ok := parseClaims(tok); ok {
			if t := claimTime(cl.Auth.SubscriptionUntil); !t.IsZero() {
				out = t
			}
		}
	}
	return out
}

// claims 是 ChatGPT 令牌（JWT）里用到的声明。只解码不验签：令牌是否有效由上游判断。
type claims struct {
	Exp     int64  `json:"exp"`
	Sub     string `json:"sub"`
	Email   string `json:"email"`
	Profile struct {
		Email string `json:"email"`
	} `json:"https://api.openai.com/profile"`
	Auth struct {
		AccountID string `json:"chatgpt_account_id"`
		PlanType  string `json:"chatgpt_plan_type"`
		ChatGPTID string `json:"chatgpt_user_id"`
		UserID    string `json:"user_id"`
		// SubscriptionUntil 是付费订阅当前周期的结束时间，在 id token 里，实测是 RFC 3339 文本（如
		// 2026-11-21T08:54:50+00:00）；Unix 秒、毫秒也认。订阅过期降成 Free 后仍可能留着。
		SubscriptionUntil json.RawMessage `json:"chatgpt_subscription_active_until"`
	} `json:"https://api.openai.com/auth"`
}

// claimTime 解析令牌声明里的时间：RFC 3339 文本（不带时区的按 UTC），或 Unix 秒、毫秒（数字或数字文本，大于 1e12 的按毫秒）。认不出、
// 为空或不是正数时返回零值。
func claimTime(raw json.RawMessage) time.Time {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw) // 数字
	}
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999", s); err == nil { // 不带时区的按 UTC
		return t
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	if n > 1e12 {
		return time.UnixMilli(int64(n))
	}
	return time.UnixMilli(int64(n * 1000))
}

func (cl *claims) email() string {
	if cl.Email != "" {
		return cl.Email
	}
	return cl.Profile.Email
}

func (cl *claims) userID() string {
	switch {
	case cl.Auth.ChatGPTID != "":
		return cl.Auth.ChatGPTID
	case cl.Auth.UserID != "":
		return cl.Auth.UserID
	}
	return ""
}

func parseClaims(jwt string) (*claims, bool) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, false
	}
	var cl claims
	if json.Unmarshal(payload, &cl) != nil {
		return nil, false
	}
	return &cl, true
}

// expiry 返回 JWT 的过期时间，不是 JWT 或没有 exp 时为零值。
func expiry(jwt string) time.Time {
	if cl, ok := parseClaims(jwt); ok && cl.Exp > 0 {
		return time.Unix(cl.Exp, 0)
	}
	return time.Time{}
}

// renewAt 返回该用 refresh token 续期的时间：到期（exp）前 refreshLead。离上次刷新不到 refreshLead 时往后推，最晚到期前
// refreshMargin：上游给的令牌有效期很短时，不会每次取令牌都去刷新。不知道到期时间、没有 refresh token 时为零值。
func (c *credential) renewAt(exp time.Time) time.Time {
	if exp.IsZero() || c.RefreshToken == "" {
		return time.Time{}
	}
	at, last := exp.Add(-refreshLead), exp.Add(-refreshMargin)
	if c.RefreshedAt > 0 {
		if t := time.UnixMilli(c.RefreshedAt).Add(refreshLead); t.After(at) {
			at = t
		}
	}
	if at.After(last) {
		return last
	}
	return at
}

// importedTokens 是从粘贴的凭据里取出的令牌。installation 是凭据里带的安装身份（登录添加时换令牌的结果里有），
// 没有时导入生成一个。
type importedTokens struct {
	access, refresh, id, accountID, installation, pat string
}

// tokenMaxLen 是单个令牌的最大长度，防止把整段文本当成令牌。
const tokenMaxLen = 16 << 10

// parseImport 从管理端粘贴的凭据里取令牌。认的格式：
//   - JSON：官方 auth.json（tokens 里的 access_token、refresh_token、id_token、account_id，或 personal_access_token），
//     token 三件套（驼峰或下划线写法，可以嵌在 tokens、credentials 等对象里），accounts 数组只有一项时取那一项，
//     按平台分组的账号文件（documents，见 flattenDocuments）同样；
//   - 单个令牌：at- 开头的是 PAT，JWT 是 access token，其余是 refresh token。
//
// 至少要有 access token 或 refresh token。PAT 当 access token，附带的 refresh token、id token 不要（PAT 不续期）。
func parseImport(raw string) (importedTokens, error) {
	raw = strings.TrimSpace(raw)
	var t importedTokens
	if !strings.HasPrefix(raw, "{") && !strings.HasPrefix(raw, "[") {
		if raw == "" || len(raw) > tokenMaxLen || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
			return t, fmt.Errorf("%w：应是 auth.json、token 三件套 JSON，或单个 access token、refresh token、PAT", upstream.ErrInvalidCredential)
		}
		if _, ok := parseClaims(raw); ok || isPAT(raw) {
			t.access = raw
		} else {
			t.refresh = raw
		}
		return t, nil
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return t, fmt.Errorf("%w：JSON 格式不对", upstream.ErrInvalidCredential)
	}
	// 外层是 {"data":{"accounts":[...]}}、{"accounts":[...]}、按平台分组的 documents 或数组时，只认一项（多项由管理端
	// 拆开逐个导入）。
	if m, ok := v.(map[string]any); ok {
		v = flattenDocuments(m)
	}
	if m, ok := v.(map[string]any); ok {
		if d, ok := m["data"].(map[string]any); ok && d["accounts"] != nil {
			v = d
		}
	}
	if m, ok := v.(map[string]any); ok && m["accounts"] != nil {
		v = m["accounts"]
	}
	if list, ok := v.([]any); ok {
		if len(list) != 1 {
			return t, fmt.Errorf("%w：一份凭据只能是一个账号（多个账号请每行一份，或用 JSON 数组）", upstream.ErrInvalidCredential)
		}
		v = list[0]
	}
	if m, ok := v.(map[string]any); ok {
		if err := checkImportKind(m); err != nil {
			return t, err
		}
	}
	walkTokens(v, &t)
	if t.pat != "" && t.access == "" && t.refresh == "" { // 同时有 OAuth 令牌时用能续期的 OAuth
		t.access = t.pat
	}
	if isPAT(t.access) {
		t.refresh, t.id = "", ""
	}
	if t.access == "" && t.refresh == "" {
		return t, fmt.Errorf("%w：没找到 access token 或 refresh token", upstream.ErrInvalidCredential)
	}
	return t, nil
}

// walkTokens 在 JSON 里找令牌字段（任意深度，同名的取先找到的）。
func walkTokens(v any, t *importedTokens) {
	switch x := v.(type) {
	case map[string]any:
		for k, vv := range x {
			s, isStr := vv.(string)
			s = strings.TrimSpace(s)
			if !isStr {
				walkTokens(vv, t)
				continue
			}
			var dst *string
			switch k {
			case "access_token", "accessToken":
				dst = &t.access
			case "refresh_token", "refreshToken":
				dst = &t.refresh
			case "id_token", "idToken":
				dst = &t.id
			case "account_id", "accountId", "chatgpt_account_id", "chatgptAccountId":
				dst = &t.accountID
			case "personal_access_token", "personalAccessToken":
				if isPAT(s) {
					dst = &t.pat
				}
			case "installation_id", "installationId":
				if _, err := surfaceStableID(s); err == nil {
					dst = &t.installation
				}
			}
			if dst != nil && *dst == "" && s != "" && len(s) <= tokenMaxLen {
				*dst = s
			}
		}
	case []any:
		for _, vv := range x {
			walkTokens(vv, t)
		}
	}
}

// newInstallationID 生成一个安装身份（UUID v4）。
func newInstallationID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}
