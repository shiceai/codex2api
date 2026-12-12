package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 登录添加账号（upstream.Authorizer）：官方 Codex 客户端的 OAuth 授权码加 PKCE 登录。授权页套在 Codex 桌面版的
// 登录页里，登录后跳回本机的回调地址（服务不监听，管理员把地址栏里的地址粘贴回来），再用授权码换令牌。
// 换令牌的请求照 codex login 的实抓（0.177.1）。CLI 的授权链接是直接打开 authorizeURL（回调地址、scope 同这里，
// 另带 id_token_add_organizations=true、codex_cli_simplified_flow=true，没有稳定 ID），这里有意保留桌面版的登录页：
// 授权页在管理员自己的浏览器里打开，不经网关的出口。
const (
	authorizeURL   = "https://auth.openai.com/oauth/authorize"
	desktopAuthURL = "https://chatgpt.com/codex/desktop-auth"
	redirectURI    = "http://127.0.0.1:1455/auth/callback"
	authScope      = "openid profile email offline_access api.connectors.read api.connectors.invoke"
	// stableIDDomain 是从安装身份算授权页里稳定 ID 的域分隔串（末尾带 \0）。
	stableIDDomain = "openai/codex-desktop/surface-stable-id/v1\x00"
	// loginOriginator 是授权链接里的客户端名，不跟画像走：codex exec 不做登录，登录是 codex login（实抓 2026-12-12，
	// 授权链接带 originator=codex_cli_rs）。换令牌请求不带客户端身份头。
	loginOriginator = "codex_cli_rs"
)

var _ upstream.Authorizer = (*Adapter)(nil)

// AuthURL 返回授权链接。session 是新账号的安装身份：授权页带上由它算出的稳定 ID，换到的凭据沿用它。
func (a *Adapter) AuthURL(state, verifier string) (string, string, error) {
	installation := newInstallationID()
	stable, err := surfaceStableID(installation)
	if err != nil {
		return "", "", err
	}
	challenge := sha256.Sum256([]byte(verifier))
	inner := url.Values{
		"response_type":              {"code"},
		"client_id":                  {oauthClientID},
		"redirect_uri":               {redirectURI},
		"code_challenge":             {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method":      {"S256"},
		"state":                      {state},
		"scope":                      {authScope},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
		"originator":                 {loginOriginator},
		"source_surface_stable_id":   {stable},
		"codex_origin_stable_id":     {stable},
		"codex_streamlined_login":    {"true"},
	}
	outer := url.Values{
		"authorize_url":           {authorizeURL + "?" + inner.Encode()},
		"codex_streamlined_login": {"true"},
		"no_universal_links":      {"1"},
	}
	return desktopAuthURL + "?" + outer.Encode(), installation, nil
}

// surfaceStableID 从安装身份（UUID）算出授权页的稳定 ID：域分隔串加 UUID 的 16 个字节做 SHA-256，取前 16 字节，
// 按 UUID v4 设好版本和变体位。
func surfaceStableID(installation string) (string, error) {
	raw, err := hex.DecodeString(strings.ReplaceAll(installation, "-", ""))
	if err != nil || len(raw) != 16 {
		return "", fmt.Errorf("codex: installation id %q is not a UUID", installation)
	}
	sum := sha256.Sum256(append([]byte(stableIDDomain), raw...))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// exchangeHeaderOrder 是登录换令牌请求的请求头顺序（全小写，实抓 2026-12-12，codex login）：不带客户端身份头，
// 所以这里不用画像（出网的 TLS 指纹仍按账号的画像，由通用层选出口）。
var exchangeHeaderOrder = []string{"content-type", "accept", "accept-encoding", "host", "content-length"}

// Exchange 用授权码换令牌，返回能交给 Import 的凭据（三个令牌加安装身份）。表单字段按实抓的顺序拼（url.Values 会按
// 名字排序，和官方不同）。
func (a *Adapter) Exchange(ctx context.Context, hc *http.Client, code, verifier, session, _ string) (string, error) {
	form := "grant_type=authorization_code&client_id=" + url.QueryEscape(oauthClientID) + "&code=" + url.QueryEscape(code) +
		"&redirect_uri=" + url.QueryEscape(redirectURI) + "&code_verifier=" + url.QueryEscape(verifier)
	resp, err := outbound.Post(outbound.WithHeaderOrder(ctx, exchangeHeaderOrder), hc, a.tokenEndpoint(), []byte(form), func(h http.Header) {
		h.Set("Content-Type", "application/x-www-form-urlencoded")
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
		f := classifyExchange(resp.StatusCode, bytes.ReplaceAll(raw, []byte(code), []byte("[REDACTED]")))
		return "", &f
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	if json.Unmarshal(raw, &out) != nil || out.AccessToken == "" {
		f := upstream.NewFailure(http.StatusBadGateway, upstream.KindServerError, "换令牌的响应里没有 access token", nil)
		return "", &f
	}
	if _, err := surfaceStableID(session); err != nil {
		session = newInstallationID()
	}
	cred, _ := json.Marshal(map[string]string{"access_token": out.AccessToken, "refresh_token": out.RefreshToken,
		"id_token": out.IDToken, "installation_id": session})
	return string(cred), nil
}

// classifyExchange 给换令牌失败分类：OAuth 的错误体是 {"error":"invalid_grant","error_description":"…"}，
// 也认 Codex 后端那种 {"error":{"code","message"}}。4xx 是授权码不对（过期、用过），其余是上游的问题。
func classifyExchange(status int, body []byte) upstream.Failure {
	e := parseAPIError(body)
	var desc struct {
		Description string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &desc)
	msg := strings.TrimSpace(desc.Description)
	if msg == "" {
		msg = e.Message
	}
	if e.Code != "" {
		msg = strings.TrimSpace(e.Code + " " + msg)
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	kind := upstream.KindServerError
	if status/100 == 4 && status != http.StatusTooManyRequests {
		kind = upstream.KindClientError
	}
	f := upstream.NewFailure(status, kind, msg, body)
	f.Reason, f.Type = e.Code, e.Type
	return f
}
