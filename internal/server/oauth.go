package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 登录添加账号（上游适配实现 upstream.Authorizer 时可用）：管理端打开授权链接，在浏览器里登录上游账号，把跳转后的
// 地址粘贴回来完成添加；也用来重新授权已有的账号（只认同一个上游账号）。授权会话只在内存里：有效 10 分钟、只能完成
// 一次，重启后作废。没有不鉴权的回调接口，start 和 complete 都走管理端鉴权。
const (
	oauthSessionTTL  = 10 * time.Minute
	oauthMaxSessions = 20
)

// codeOAuthRestart 是授权会话已作废（过期、用过、换凭据失败）时错误响应里的 code：管理端据此换一个新的授权链接。
const codeOAuthRestart = "oauth_restart"

type oauthSession struct {
	state    string
	verifier string
	// data 是适配留到换凭据时用的数据（见 upstream.Authorizer.AuthURL）。
	data string
	// accountID 非 0 时是重新授权这个账号：登录的必须是同一个上游账号，换凭据经它绑定的代理出网。
	accountID int64
	expires   time.Time
}

type oauthSessions struct {
	mu sync.Mutex
	m  map[string]*oauthSession
}

// add 保存会话，顺带清掉过期的；会话太多时丢掉最早过期的。
func (o *oauthSessions) add(id string, sess *oauthSession) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.m == nil {
		o.m = map[string]*oauthSession{}
	}
	now := time.Now()
	for k, v := range o.m {
		if now.After(v.expires) {
			delete(o.m, k)
		}
	}
	for len(o.m) >= oauthMaxSessions {
		var oldest string
		for k, v := range o.m {
			if oldest == "" || v.expires.Before(o.m[oldest].expires) {
				oldest = k
			}
		}
		delete(o.m, oldest)
	}
	o.m[id] = sess
}

// get 返回未过期的会话。
func (o *oauthSessions) get(id string) (*oauthSession, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	sess, ok := o.m[id]
	if !ok || time.Now().After(sess.expires) {
		return nil, false
	}
	return sess, true
}

// take 取出并删除会话，同一个会话只能完成一次；并发的第二次拿不到。
func (o *oauthSessions) take(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.m[id]; !ok {
		return false
	}
	delete(o.m, id)
	return true
}

// randomToken 返回 n 字节随机数的 base64url 编码（不带填充）。
func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand 在受支持的平台上不会失败
	return base64.RawURLEncoding.EncodeToString(b)
}

// accountError 写取账号失败的错误：账号不存在时用 notFound 说明。
func accountError(w http.ResponseWriter, err error, notFound string) {
	if errors.Is(err, store.ErrNotFound) {
		adminError(w, http.StatusNotFound, notFound)
		return
	}
	adminError(w, http.StatusInternalServerError, err.Error())
}

// oauthRestart 写授权会话已作废的错误，管理端换一个新的授权链接后重新登录。
func oauthRestart(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": codeOAuthRestart})
}

// adminOAuthStart 开始一次登录：返回授权链接和会话 ID。带 account_id 时是重新授权这个账号。
func (s *Service) adminOAuthStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID int64 `json:"account_id"`
	}
	if !decodeAdminJSON(w, r, 1<<10, &req) {
		return
	}
	auth, ok := s.relay.Upstream().(upstream.Authorizer)
	if !ok {
		adminError(w, http.StatusBadRequest, "这个上游不支持登录添加，请粘贴凭据导入")
		return
	}
	if req.AccountID != 0 {
		if _, err := s.store.GetAccount(r.Context(), s.enc, req.AccountID); err != nil {
			accountError(w, err, "账号不存在")
			return
		}
	}
	idBytes := make([]byte, 16)
	_, _ = rand.Read(idBytes)
	sess := &oauthSession{
		state:     randomToken(32),
		verifier:  randomToken(32), // 43 个字符，PKCE 要求 43～128
		accountID: req.AccountID,
		expires:   time.Now().Add(oauthSessionTTL),
	}
	authURL, data, err := auth.AuthURL(sess.state, sess.verifier)
	if err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess.data = data
	id := hex.EncodeToString(idBytes)
	s.oauth.add(id, sess)
	// 打开添加账号弹窗就会生成，不代表真的去登录了，只记 debug；添加成功时导入逻辑会记 info。
	slog.DebugContext(r.Context(), "已生成授权链接", "reauthorize", req.AccountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"auth_url":   authURL,
		"expires_at": sess.expires.UnixMilli(),
	})
}

// callbackQuery 从粘贴的内容里取出回调参数：通常是浏览器地址栏里的完整地址，也接受只粘贴了问号后面的部分。
func callbackQuery(raw string) url.Values {
	raw = strings.TrimSpace(raw)
	if u, err := url.Parse(raw); err == nil && u.RawQuery != "" {
		return u.Query()
	}
	q, _ := url.ParseQuery(strings.TrimPrefix(raw, "?"))
	return q
}

// adminOAuthComplete 用粘贴回来的回调地址完成登录：核对 state，用授权码换凭据，再按导入流程添加账号（重新授权时
// 换上已有账号的凭据）。回调地址和会话对不上时会话保留，可以重新粘贴；核对通过后会话即作废。
func (s *Service) adminOAuthComplete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID   string `json:"session_id"`
		CallbackURL string `json:"callback_url"`
		// Proxy 是新账号要绑定的代理，换凭据就经它出网；不传为直连。重新授权时不用，沿用账号绑定的代理。
		Proxy *proxyChoice `json:"proxy"`
	}
	if !decodeAdminJSON(w, r, 1<<16, &req) {
		return
	}
	auth, ok := s.relay.Upstream().(upstream.Authorizer)
	if !ok {
		adminError(w, http.StatusBadRequest, "这个上游不支持登录添加，请粘贴凭据导入")
		return
	}
	sess, ok := s.oauth.get(req.SessionID)
	if !ok {
		oauthRestart(w, http.StatusBadRequest, "授权链接已过期或已使用，请用新的链接重新登录")
		return
	}
	q := callbackQuery(req.CallbackURL)
	if e := q.Get("error"); e != "" {
		s.oauth.take(req.SessionID)
		msg := "上游返回错误：" + e
		if d := q.Get("error_description"); d != "" {
			msg += "（" + d + "）"
		}
		if e == "access_denied" {
			msg = "授权被取消（access_denied）"
		}
		oauthRestart(w, http.StatusBadRequest, msg+"，请用新的链接重新登录")
		return
	}
	code := q.Get("code")
	if code == "" || q.Get("state") == "" {
		adminError(w, http.StatusBadRequest, "没有找到授权码，请粘贴浏览器地址栏里的完整地址")
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(sess.state)) != 1 {
		adminError(w, http.StatusBadRequest, "这个地址不是本次授权的回调，请确认粘贴的是刚才登录后的地址")
		return
	}
	if !s.oauth.take(req.SessionID) {
		oauthRestart(w, http.StatusBadRequest, "授权链接已过期或已使用，请用新的链接重新登录")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), importTimeout)
	defer cancel()
	var target *store.Account
	var proxy *store.Proxy
	var err error
	if sess.accountID != 0 {
		if target, err = s.store.GetAccount(ctx, s.enc, sess.accountID); err != nil {
			accountError(w, err, "要重新授权的账号已经删除")
			return
		}
		if target.ProxyID != 0 {
			if proxy, err = s.store.GetProxy(ctx, s.enc, target.ProxyID); err != nil && !errors.Is(err, store.ErrNotFound) {
				adminError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	} else if proxy, err = s.resolveProxyChoice(ctx, req.Proxy); err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	proxyURL := ""
	if proxy != nil {
		proxyURL = proxy.URL
	}
	// 出网身份同导入：重新授权时用目标账号的画像，新账号用默认的。
	var acc upstream.Account
	if target != nil {
		acc.Settings = target.UpstreamSettings
	}
	rt, err := s.relay.Route(proxyURL, acc)
	if err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	cred, err := auth.Exchange(ctx, rt.Control, code, sess.verifier, sess.data, acc.Settings)
	if err != nil {
		slog.WarnContext(ctx, "登录后换取凭据失败", "err", err)
		exchangeError(w, err)
		return
	}
	res, err := s.importCredential(ctx, cred, proxy, target)
	if err != nil {
		slog.WarnContext(ctx, "登录添加账号失败", "err", err)
		importError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// exchangeError 写用授权码换凭据失败的说明。授权码只能用一次，都要用新的链接重新登录。
func exchangeError(w http.ResponseWriter, err error) {
	var f *upstream.Failure
	msg := "换取凭据失败："
	switch {
	case outbound.IsProxyError(err):
		msg += proxyFailure(err)
	case errors.Is(err, context.DeadlineExceeded):
		msg += "上游没有及时响应"
	case errors.As(err, &f):
		detail := f.Message
		if detail == "" {
			detail = http.StatusText(f.Status)
		}
		msg += "上游返回 " + detail
	default:
		msg += err.Error()
	}
	oauthRestart(w, http.StatusBadGateway, msg+"，请用新的链接重新登录")
}
