// Package codex 是 Codex 上游的适配：ChatGPT 账号（官方 Codex CLI 登录的 OAuth 令牌）经 chatgpt.com 的 Codex 后端
// 调用模型。
//
// 请求形态照官方 Codex CLI 的实抓：0.175.0（2026-12-09）的模型目录、生成请求的 HTTP 和 WebSocket，0.177.1
// （2026-12-12）的令牌刷新、额度、登录换令牌的请求。额度的响应、部分请求体改写和错误代码还没实抓核对（标"未实抓核对"
// 的地方）。
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 上游地址都实抓核对过。
const (
	backendBase   = "https://chatgpt.com/backend-api"
	responsesPath = "/codex/responses"
	modelsPath    = "/codex/models"
	usagePath     = "/wham/usage"
	tokenURL      = "https://auth.openai.com/oauth/token"
	oauthClientID = "app_EMoamEEZ73f0CkXaXp7hrann" // 设备码登录的实抓里也是它（0.174.0，2026-12-06）
)

// 客户端身份（originator、UA、TLS 指纹）按画像定，见 profile.go。客户端版本只用请求形态核对过的（见 version.go）。

const (
	// refreshLead 是 access token（有效期约 10 天）到期前多久开始续期。官方 CLI 到期前 5 分钟才刷新，这里提前一天：
	// refresh token 已经作废时，还有一天可以重新授权，账号不会当场断掉。
	refreshLead = 24 * time.Hour
	// refreshRetry 是提前续期遇到临时故障（连不上、上游出错）后多久再试。
	refreshRetry = time.Hour
	// refreshMargin 是 access token 离过期不到这么久时不再用它：必须刷新，失败就取不到令牌。
	refreshMargin = 5 * time.Minute
	// controlBodyLimit 是控制面响应（令牌、模型目录、额度）读取的上限。
	controlBodyLimit = 4 << 20
)

// Adapter 是 Codex 上游适配，零值可用。
type Adapter struct {
	// VersionTableURL 是核对表的地址（见 version.go），空用 DefaultVersionTableURL；VersionTableOff 时不拉，只用内置的。
	VersionTableURL string
	VersionTableOff bool

	// 测试替换：now 是当前时间（nil 用 time.Now），backend、token 是上游地址（空用 backendBase、tokenURL）。
	now     func() time.Time
	backend string
	token   string
	// registry 是查官方客户端版本的地址（空用 npmLatestURL），测试替换。
	registry string
	// turns 记上游签发的轮次状态是哪个账号的（见 turnStates）。
	turns turnStates
	// version 是从核对表换用（或从库里恢复）的客户端版本，没有时为 nil（用内置核对表的 builtinVersion）；official 是
	// 最近查到的 npm 正式版。见 version.go。
	version  atomic.Pointer[string]
	official atomic.Pointer[officialVersion]
	// defProfile 是全局默认客户端画像（见 profile.go），没有时为 nil（用内置的 defaultProfileID）。启动时从设置恢复、
	// 管理端可改；账号没单独覆盖画像时用它。
	defProfile atomic.Pointer[clientProfile]
	// ws 是上游 WebSocket 的连接池（见 ws.go），cookies 是各账号生成请求带的 Cookie（见 cookies.go）。
	ws      wsPool
	cookies cookieJar
}

func (a *Adapter) backendURL(path string) string {
	if a.backend != "" {
		return a.backend + path
	}
	return backendBase + path
}

func (a *Adapter) tokenEndpoint() string {
	if a.token != "" {
		return a.token
	}
	return tokenURL
}

var (
	_ upstream.Upstream       = (*Adapter)(nil)
	_ upstream.Pinger         = (*Adapter)(nil)
	_ upstream.VersionChecker = (*Adapter)(nil)
	_ upstream.Fingerprinter  = (*Adapter)(nil)
	_ upstream.InputLimiter   = (*Adapter)(nil)
)

// maxInputChars 是一条用户消息的文字上限：官方 CLI 的 MAX_USER_INPUT_TEXT_CHARS（codex-rs/protocol/src/user_input.rs，
// rust-v0.178.0）。终端 CLI 和 Desktop、VS Code 用的 app-server 发送前都按它检查一轮的输入，超过时在本地报错，不发给上游。
const maxInputChars = 1 << 20

// MaxInputChars 返回一条用户消息的文字上限（见 maxInputChars）。
func (a *Adapter) MaxInputChars() int { return maxInputChars }

// pingURL 是代理测试测延迟的地址：chatgpt.com 在 Cloudflare 后面，它的 trace 地址和生成请求走同一个接入点，
// 不带账号信息、响应很小。
const pingURL = "https://chatgpt.com/cdn-cgi/trace"

// PingURL 返回代理测试测延迟用的地址。
func (a *Adapter) PingURL() string { return pingURL }

func (a *Adapter) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// Import 认出粘贴的凭据（见 parseImport）：没有 access token 或它已过期时用 refresh token 换一份，从令牌里认出账号，
// 生成安装身份（凭据里带了的沿用），再取模型目录和额度作为第一份快照。
func (a *Adapter) Import(ctx context.Context, hc *http.Client, raw, settings string) (*upstream.Imported, error) {
	t, err := parseImport(raw)
	if err != nil {
		return nil, err
	}
	c := &credential{AccessToken: t.access, RefreshToken: t.refresh, IDToken: t.id, AccountID: t.accountID,
		InstallationID: t.installation}
	if c.InstallationID == "" {
		c.InstallationID = newInstallationID()
	}
	// 新账号还没有按账号的画像覆盖，用全局默认画像；重新授权时用这个账号自己的画像。
	p := a.profileFor(upstream.Account{Settings: settings})
	exp := expiry(c.AccessToken)
	switch {
	case isPAT(c.AccessToken):
		if err := a.patIdentity(ctx, hc, c, p); err != nil {
			return nil, err
		}
	case c.AccessToken == "", !exp.IsZero() && exp.Sub(a.clock()) <= refreshMargin && c.RefreshToken != "":
		if err := a.refresh(ctx, hc, c, p, refreshProactive); err != nil {
			return nil, err
		}
	case !exp.IsZero() && !exp.After(a.clock()):
		return nil, fmt.Errorf("%w：access token 已过期，又没有 refresh token，无法续期", upstream.ErrInvalidCredential)
	}
	c.applyClaims()
	if c.AccountID == "" {
		return nil, fmt.Errorf("%w：令牌里没有 ChatGPT 账号 ID（account_id）", upstream.ErrInvalidCredential)
	}
	snap, err := a.snapshot(ctx, hc, c, p, upstream.PartModels|upstream.PartQuota)
	if err != nil {
		return nil, err
	}
	return &upstream.Imported{Identity: c.identity(), Credential: c.encode(), Hint: c.hint(), Snapshot: snap}, nil
}

// Token 返回 access token：离过期还早时直接给，到了续期时间（见 credential.renewAt）、已过期或 force 时用 refresh token
// 刷新（三个令牌各自轮换，没给的沿用旧的），返回新凭据。提前续期失败时原来的令牌照用，附上原因：refresh token 失效的到快过期
// 时才再试，临时故障隔 refreshRetry 再试；账号被停用的直接报错。没有 refresh token 的账号令牌过期后不能续期，按凭据失效处理。
func (a *Adapter) Token(ctx context.Context, hc *http.Client, acc upstream.Account, force bool) (upstream.Token, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return upstream.Token{}, err
	}
	exp := expiry(c.AccessToken)
	now := a.clock()
	usable := c.AccessToken != "" && (exp.IsZero() || exp.Sub(now) > refreshMargin)
	renew := c.renewAt(exp)
	if !force && usable && (renew.IsZero() || now.Before(renew)) {
		return upstream.Token{Access: c.AccessToken, Expires: exp, RenewAt: renew}, nil
	}
	if c.RefreshToken == "" {
		if !force && c.AccessToken != "" && exp.After(now) {
			return upstream.Token{Access: c.AccessToken, Expires: exp}, nil
		}
		msg := "access token 已失效，账号没有 refresh token，无法续期"
		if isPAT(c.AccessToken) {
			msg = "PAT 已失效（过期或已撤销），要换新的重新导入"
		}
		f := upstream.NewFailure(http.StatusUnauthorized, upstream.KindUnauthorized, msg, nil)
		return upstream.Token{}, &f
	}
	reason := refreshProactive
	if force {
		reason = refreshUnauthorized
	}
	if err := a.refresh(ctx, hc, c, a.profileFor(acc), reason); err != nil {
		var f *upstream.Failure
		refused := errors.As(err, &f)
		if force || !usable || refused && f.Kind == upstream.KindTOSViolation {
			return upstream.Token{}, err
		}
		retry := exp.Add(-refreshMargin)
		if next := now.Add(refreshRetry); next.Before(retry) && !(refused && f.Kind == upstream.KindUnauthorized) {
			retry = next
		}
		return upstream.Token{Access: c.AccessToken, Expires: exp, RenewAt: retry, RenewErr: err}, nil
	}
	exp = expiry(c.AccessToken)
	return upstream.Token{Access: c.AccessToken, Expires: exp, RenewAt: c.renewAt(exp), Credential: c.encode()}, nil
}

// Refresh 取模型目录和（或）额度。邮箱、套餐取自凭据，额度接口给了套餐时以它为准。
func (a *Adapter) Refresh(ctx context.Context, hc *http.Client, acc upstream.Account, token string, what upstream.Parts) (upstream.Snapshot, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return upstream.Snapshot{}, err
	}
	c.AccessToken = token
	return a.snapshot(ctx, hc, c, a.profileFor(acc), what)
}

func (a *Adapter) snapshot(ctx context.Context, hc *http.Client, c *credential, p *clientProfile, what upstream.Parts) (upstream.Snapshot, error) {
	snap := upstream.Snapshot{Email: c.Email, PlanExpires: c.planExpires()}
	plan := c.PlanType
	if what&upstream.PartModels != 0 {
		models, tag, err := a.fetchModels(ctx, hc, c, p)
		if err != nil {
			return snap, err
		}
		snap.Models, snap.ModelsTag = models, tag
	}
	if what&upstream.PartQuota != 0 {
		u, err := a.fetchUsage(ctx, hc, c, p)
		if err != nil {
			return snap, err
		}
		snap.Quota, snap.ResetCredits, snap.Credits = u.windows(snap.Models), u.resetCredits(), u.credits()
		if u.PlanType != "" {
			plan = u.PlanType
		}
	}
	snap.Plan, snap.Tier = planOf(plan)
	return snap, nil
}

// modelHeaders 是模型接口（生成、模型目录）的请求头：客户端身份、版本、令牌和账号（实抓核对过；生成请求关了 WebSocket
// 时不带版本，见 Send）。
func (a *Adapter) modelHeaders(h http.Header, c *credential, p *clientProfile) {
	h.Set("Authorization", "Bearer "+c.AccessToken)
	h.Set("Chatgpt-Account-Id", c.AccountID)
	h.Set("Originator", clientOriginator)
	h.Set("Version", a.ClientVersion())
	h.Set("User-Agent", p.userAgent(a.ClientVersion(), false))
}

// accountHeaders 是账号接口（额度）的请求头：不带 originator 和版本（实抓 2026-12-12，app-server 查额度）。
func (a *Adapter) accountHeaders(h http.Header, c *credential, p *clientProfile) {
	h.Set("Authorization", "Bearer "+c.AccessToken)
	h.Set("Chatgpt-Account-Id", c.AccountID)
	h.Set("User-Agent", p.userAgent(a.ClientVersion(), false))
}

// getJSON 发一个控制面 GET，2xx 时把正文解到 out、返回响应头；非 2xx 返回分好类的 *upstream.Failure。Accept 默认
// application/json，headers 可以改。响应还压缩着时（自己设了 Accept-Encoding、又没经出口按顺序发）在这里解压。
func (a *Adapter) getJSON(ctx context.Context, hc *http.Client, u string, headers func(http.Header), out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	headers(req.Header)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _, err := outbound.DecodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, controlBodyLimit))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		f := a.Classify(resp.StatusCode, resp.Header, raw, a.clock())
		return nil, &f
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("codex: decode %s: %w", u, err)
	}
	return resp.Header, nil
}

// Send 按 Codex 的要求改写请求体（见 prepareBody）后发出：允许 WebSocket 且认得出对话时先试 WebSocket（见
// sendWS），没发出去的走 HTTP（zstd 压缩、SSE），预热走不了 WebSocket 时网关自己回（见 prewarmCall）。客户端请求头
// 里 Codex 协议的部分按账号映射后一起发（见 forwardHeaders），上游签发的轮次状态回给客户端（客户端是 WebSocket 时
// 写成 codex.response.metadata 事件，和上游在 WebSocket 上给的一样）。req.RepairReasoning 时去掉历史里上游认不出的
// 推理条目，加密内容被拒时去掉后走 HTTP 重发一次（见 reasoning.go）。
func (a *Adapter) Send(ctx context.Context, hc *http.Client, acc upstream.Account, token string, req *upstream.Request) (*upstream.Call, error) {
	c, err := parseCredential(acc.Credential)
	if err != nil {
		return nil, err
	}
	c.AccessToken = token
	prepared, err := prepareBody(req.Body, req.Model, c.InstallationID, req.Native, req.Timezone, req.StripWorkspaceGit)
	if err != nil {
		return nil, err
	}
	if req.RepairReasoning {
		if n := dropBareReasoning(prepared); n > 0 {
			slog.InfoContext(ctx, "去掉了历史里没有加密内容的推理条目", "account_id", acc.ID, "items", n)
		}
	}
	// repair 在加密内容被拒后去掉推理条目，返回要不要重发：只重发一次，没有可去掉的不重发。
	repaired := !req.RepairReasoning
	repair := func() bool {
		if repaired {
			return false
		}
		repaired = true
		n := dropRejectedReasoning(prepared)
		if n > 0 {
			slog.WarnContext(ctx, "上游验证不过历史里的加密推理，去掉后重发", "account_id", acc.ID, "items", n)
		}
		return n > 0
	}
	h := http.Header{}
	a.generationHeaders(h, c, a.profileFor(acc), req, prepared, acc.ID)
	if req.WebSocket && req.Conversation != "" {
		// WebSocket 的 TLS 指纹和 HTTP 不同，用出口的 WS 客户端；没给出口时回落到 HTTP 用的客户端。
		wsClient := hc
		if req.Route != nil {
			wsClient = req.Route.WS
		}
		if call, ok, err := a.sendWS(ctx, wsClient, acc, req, prepared, h, repair); ok {
			return call, err
		}
	}
	// CLI 开着 WebSocket 时改走 HTTP 的生成请求带 version，关了 WebSocket 直接走 HTTP 的不带（实抓）。
	if !req.WebSocket {
		h.Del("Version")
	}
	var sent []byte
	var resp *http.Response
	var conn outbound.ConnInfo
	for {
		// 走 WebSocket 时帧另外编码，到这里才编码完整的请求体。
		if sent, err = marshalJSON(prepared); err != nil {
			return nil, err
		}
		if prepared["generate"] == false {
			return a.prewarmCall(sent), nil
		}
		sent = httpFrame(sent, h)
		compressed, err := compress(sent)
		if err != nil {
			return nil, err
		}
		h.Set("Accept", "text/event-stream")
		h.Set("Content-Type", "application/json")
		h.Set("Content-Encoding", "zstd")
		if resp, conn, err = a.postGeneration(ctx, hc, req, compressed, h); err != nil {
			return nil, err
		}
		a.cookies.note(acc.ID, resp.Header, a.clock())
		if repaired || !encryptedRejected(resp) || !repair() {
			break
		}
		resp.Body.Close()
	}
	call := &upstream.Call{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Conn: conn, HeaderAt: time.Now(),
		RequestID: requestID(resp.Header), Body: resp.Body, Sent: sent, ModelsTag: modelsTag(resp.Header.Get(headerModelsTag)),
		ServedModel: strings.TrimSpace(resp.Header.Get(headerServedModel))}
	body := resp.Body
	meta := map[string]string{}
	if ts := resp.Header.Get(headerTurnState); ts != "" {
		a.turns.note(ts, acc.ID, a.clock())
		call.ClientHeader = http.Header{headerTurnState: {ts}}
		meta[strings.ToLower(headerTurnState)] = ts
	}
	if rerouted(call.ServedModel, req.Model) {
		if call.ClientHeader == nil {
			call.ClientHeader = http.Header{}
		}
		call.ClientHeader.Set(headerServedModel, call.ServedModel)
		meta[strings.ToLower(headerServedModel)] = call.ServedModel
	}
	if req.ClientWebSocket && resp.StatusCode/100 == 2 && len(meta) > 0 {
		body = prepend(metadataEvent(meta), resp.Body)
	}
	if resp.StatusCode/100 == 2 {
		call.Stream = upstream.NewStream(body, call.HeaderAt, a.classifyEvent)
		call.Stream.SetRewrite(clientRewrite(req.Header))
		call.Body = call.Stream
	}
	return call, nil
}

// generationHeaders 是生成请求（HTTP 和 WebSocket 握手）共有的请求头：客户端身份、令牌和账号，客户端的 Codex 协议头
// （按账号映射），请求 ID、安装身份、路由提示，账号的 Cookie。
func (a *Adapter) generationHeaders(h http.Header, c *credential, p *clientProfile, req *upstream.Request, body map[string]any, accountID int64) {
	a.modelHeaders(h, c, p)
	// 生成请求和 WebSocket 握手的 UA 带应用后缀（实抓），models 不带，所以这里覆盖 modelHeaders 设的 UA。
	h.Set("User-Agent", p.userAgent(a.ClientVersion(), true))
	a.forwardHeaders(h, req.Header, c.InstallationID, accountID, req.StripWorkspaceGit)
	// 官方 CLI 的请求 ID 就是会话 ID（实抓）；客户端没给时依次用线程 ID、会话 ID（都已映射），再没有就随机生成。
	if h.Get("X-Client-Request-Id") == "" {
		id := h.Get("Thread-Id")
		if id == "" {
			id = h.Get("Session-Id")
		}
		if id == "" {
			id = newInstallationID()
		}
		h.Set("X-Client-Request-Id", id)
	}
	h.Set(headerInstallationID, c.InstallationID)
	// 自动审核的请求（带 x-codex-guardian）不带路由提示。未实抓核对。
	if req.Header.Get("X-Codex-Guardian") == "" {
		h.Set(headerRoutingHint, routingHint(body, req.Model))
	}
	if ck := a.cookies.header(accountID, a.clock()); ck != "" {
		h.Set("Cookie", ck)
	}
}

// requestID 取上游给的请求 ID：x-oai-request-id（实抓里生成请求的响应头带它），没有时依次用 x-request-id、
// Cloudflare 的 cf-ray。
func requestID(h http.Header) string {
	for _, k := range []string{"X-Oai-Request-Id", "X-Request-Id"} {
		if id := h.Get(k); id != "" {
			return id
		}
	}
	return h.Get("Cf-Ray")
}

// routingHint 是 x-codex-routing-hint 头："model=<模型>"（WebSocket 握手实抓见过），请求带 service_tier 时加
// ";tier=<档位>"（未实抓核对）。body 是改写后的请求体（见 prepareBody）。
func routingHint(body map[string]any, model string) string {
	if tier, _ := body["service_tier"].(string); tier != "" {
		return "model=" + model + ";tier=" + tier
	}
	return "model=" + model
}

// zstdFrameHeader 是官方 CLI 请求体的 zstd 帧头（实抓 0.177.3，2026-12-13）：libzstd 3 级流式压缩，事先不知道总长，
// 所以不写原始长度、不是单段；不带校验和；窗口 2 MiB（3 级的 windowLog 21）。一块最多 128 KB，59 KB 的请求体是一个块。
var zstdFrameHeader = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x58}

// zstdWindow 是帧头声明的窗口；压缩时引用距离不超过它，换上 CLI 的帧头后仍能解开。
const zstdWindow = 2 << 20

var zstdEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderCRC(false),
	zstd.WithWindowSize(zstdWindow))

// compress 用 zstd 压缩请求体，帧头照实抓（zstdFrameHeader）。整体压缩（EncodeAll）写的帧头带原始长度、可能是单段，
// 换成 CLI 的帧头，块原样保留：分块和 CLI 相同，块里的压缩数据和 libzstd 不逐字节相同（实现不同）。
func compress(b []byte) ([]byte, error) {
	if zstdEncoder == nil {
		return nil, fmt.Errorf("codex: zstd encoder unavailable")
	}
	out := zstdEncoder.EncodeAll(b, make([]byte, 0, len(b)/3))
	var h zstd.Header
	if err := h.Decode(out); err != nil || h.HasCheckSum || h.HeaderSize > len(out) {
		return nil, fmt.Errorf("codex: unexpected zstd frame header: %v", err)
	}
	return append(append(make([]byte, 0, len(zstdFrameHeader)+len(out)-h.HeaderSize), zstdFrameHeader...), out[h.HeaderSize:]...), nil
}

// fetchModels 取账号的模型目录和它的版本标记（响应的 ETag，实抓）。
func (a *Adapter) fetchModels(ctx context.Context, hc *http.Client, c *credential, p *clientProfile) ([]upstream.Model, string, error) {
	var out modelsResponse
	u := a.backendURL(modelsPath) + "?" + url.Values{"client_version": {a.ClientVersion()}}.Encode()
	h, err := a.getJSON(outbound.WithHeaderOrder(ctx, modelsHeaderOrder), hc, u, func(h http.Header) {
		a.modelHeaders(h, c, p)
		h.Set("Accept", "*/*")                // 实抓
		h.Set("Accept-Encoding", "zstd,gzip") // 实抓
	}, &out)
	if err != nil {
		return nil, "", err
	}
	return out.catalog(), modelsTag(h.Get("Etag")), nil
}

// modelsHeaderOrder 是模型目录请求的请求头顺序（全小写，实抓），经出口时按它写（见 outbound.WithHeaderOrder）。
var modelsHeaderOrder = []string{"version", "authorization", "chatgpt-account-id", "originator", "user-agent", "accept",
	"accept-encoding", "host"}

// usageHeaderOrder 是额度请求的请求头顺序（全小写，实抓 2026-12-12）。
var usageHeaderOrder = []string{"user-agent", "authorization", "chatgpt-account-id", "accept", "accept-encoding", "host"}

// fetchUsage 取账号的额度。
func (a *Adapter) fetchUsage(ctx context.Context, hc *http.Client, c *credential, p *clientProfile) (*usageResponse, error) {
	var out usageResponse
	if _, err := a.getJSON(outbound.WithHeaderOrder(ctx, usageHeaderOrder), hc, a.backendURL(usagePath), func(h http.Header) {
		a.accountHeaders(h, c, p)
		h.Set("Accept", "*/*")                // 实抓
		h.Set("Accept-Encoding", "zstd,gzip") // 实抓
	}, &out); err != nil {
		return nil, err
	}
	out.now = a.clock()
	return &out, nil
}

// refreshHeaderOrder 是令牌刷新请求的请求头顺序（全小写，实抓 2026-12-12）：带客户端身份，不带令牌和账号头。
var refreshHeaderOrder = []string{"content-type", "originator", "user-agent", "accept", "accept-encoding", "host", "content-length"}

// 令牌刷新的原因（请求体的 refresh_reason，实抓；官方还有 scheduled、forced，我们用不到）。
const (
	refreshProactive    = "proactive_expiry"      // 快过期、已过期时主动刷新
	refreshUnauthorized = "unauthorized_recovery" // 上游拒绝了令牌，强制刷新
)

// refresh 用 refresh token 换一份新令牌，写回 c：没给的 refresh token、id token 沿用旧的，再从新令牌里更新身份。
// 请求形态照实抓（2026-12-12）：紧凑 JSON（字段按名字排），请求头见 refreshHeaderOrder。
func (a *Adapter) refresh(ctx context.Context, hc *http.Client, c *credential, p *clientProfile, reason string) error {
	body, _ := json.Marshal(map[string]string{"client_id": oauthClientID, "grant_type": "refresh_token",
		"refresh_reason": reason, "refresh_token": c.RefreshToken})
	resp, err := outbound.Post(outbound.WithHeaderOrder(ctx, refreshHeaderOrder), hc, a.tokenEndpoint(), body, func(h http.Header) {
		h.Set("Content-Type", "application/json")
		h.Set("Originator", clientOriginator)
		h.Set("User-Agent", p.userAgent(a.ClientVersion(), false))
		h.Set("Accept", "*/*")
		h.Set("Accept-Encoding", "zstd,gzip")
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec, _, err := outbound.DecodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil {
		return err
	}
	defer dec.Close()
	raw, err := io.ReadAll(io.LimitReader(dec, 64<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		f := classifyRefresh(resp.StatusCode, bytes.ReplaceAll(raw, []byte(c.RefreshToken), []byte("[REDACTED]")))
		return &f
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	if json.Unmarshal(raw, &out) != nil || out.AccessToken == "" {
		f := upstream.NewFailure(http.StatusBadGateway, upstream.KindServerError, "刷新令牌的响应里没有 access token", nil)
		return &f
	}
	c.AccessToken = out.AccessToken
	if out.RefreshToken != "" {
		c.RefreshToken = out.RefreshToken
	}
	if out.IDToken != "" {
		c.IDToken = out.IDToken
	}
	c.RefreshedAt = a.clock().UnixMilli()
	c.applyClaims()
	return nil
}
