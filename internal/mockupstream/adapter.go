package mockupstream

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// Adapter 是对接假上游（Server）的上游适配。凭据就是令牌本身（任意不含空白的串），账号身份也是它。
type Adapter struct {
	// Base 是假上游的地址，如 http://127.0.0.1:8099。
	Base string
	// version 是"声明"的官方客户端版本（见 CheckVersion），没有时为 nil。
	version atomic.Pointer[string]
}

// KindUnsupported 是假上游特有的失败（Unsupported）：适配建议换号重试、不冷却，测执行层照建议处理。
const KindUnsupported upstream.Kind = "mock_unsupported"

// tokenMaxLen 是令牌的最大长度，防止把整段文本当成令牌。
const tokenMaxLen = 512

var (
	_ upstream.Upstream       = (*Adapter)(nil)
	_ upstream.QuotaReporter  = (*Adapter)(nil)
	_ upstream.CreditReporter = (*Adapter)(nil)
	_ upstream.KindLister     = (*Adapter)(nil)
	_ upstream.Authorizer     = (*Adapter)(nil)
	_ upstream.ProxySpecifier = (*Adapter)(nil)
	_ upstream.VersionChecker = (*Adapter)(nil)
	_ upstream.ResetCrediter  = (*Adapter)(nil)
	_ upstream.InputLimiter   = (*Adapter)(nil)
)

// mockDocument 是带代理的凭据写法：{"token":"…","proxy":"http://…"}，proxy 为空串表示直连，没有这个字段表示没指定。
type mockDocument struct {
	Token string           `json:"token"`
	Proxy *json.RawMessage `json:"proxy"`
}

// parseDocument 认出 JSON 写法的凭据；不是 JSON 时 ok 为 false（整段就是令牌）。
func parseDocument(raw string) (doc mockDocument, ok bool, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "{") {
		return doc, false, nil
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return doc, true, fmt.Errorf("%w：JSON 格式不对", upstream.ErrInvalidCredential)
	}
	return doc, true, nil
}

// ImportProxy 取 JSON 凭据里的 proxy。
func (a *Adapter) ImportProxy(raw string) (string, bool, error) {
	doc, isDoc, err := parseDocument(raw)
	if err != nil || !isDoc || doc.Proxy == nil {
		return "", false, err
	}
	var proxy string
	if json.Unmarshal(*doc.Proxy, &proxy) != nil {
		return "", false, fmt.Errorf("%w：proxy 应是字符串", upstream.ErrInvalidCredential)
	}
	return proxy, true, nil
}

// RedirectURI 是假上游登录后跳回的地址：同真实上游的本机回调，服务不监听，管理员把地址栏里的地址粘贴回来。
const RedirectURI = "http://127.0.0.1:1455/mock-callback"

// AuthURL 返回假上游的授权页（不用登录，直接跳回 RedirectURI 并带上授权码）。
func (a *Adapter) AuthURL(state, verifier string) (string, string, error) {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "redirect_uri": {RedirectURI}}
	return a.Base + "/v1/oauth/authorize?" + q.Encode(), "", nil
}

// Exchange 用授权码向假上游换令牌（/v1/oauth/token），令牌就是凭据。
func (a *Adapter) Exchange(ctx context.Context, hc *http.Client, code, verifier, _, _ string) (string, error) {
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
	resp, err := outbound.Post(ctx, hc, a.Base+"/v1/oauth/token", body, func(h http.Header) {
		h.Set("Content-Type", "application/json")
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		f := a.Classify(resp.StatusCode, resp.Header, raw, time.Now())
		return "", &f
	}
	var out struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Token == "" {
		return "", fmt.Errorf("mockupstream: token response has no token")
	}
	return out.Token, nil
}

// CheckVersion 向假上游查官方客户端的最新版本（/v1/client-version），查到的就是声明的版本（假上游的请求不带它）。
func (a *Adapter) CheckVersion(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Base+"/v1/client-version", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("mock: client version: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil || out.Version == "" {
		return "", fmt.Errorf("mock: client version: bad response")
	}
	a.version.Store(&out.Version)
	return "官方最新 " + out.Version, nil
}

// ClientVersion 是声明的版本，没查过时为空。
func (a *Adapter) ClientVersion() string {
	if v := a.version.Load(); v != nil {
		return *v
	}
	return ""
}

// UseVersion 换用落了库的版本：只认假上游的版本号（mock- 开头），开发库换接真实上游后留下的不当真。
func (a *Adapter) UseVersion(v string) {
	if strings.HasPrefix(v, "mock-") {
		a.version.Store(&v)
	}
}

// VersionLag 返回假上游的最新版本：声明的就是查到的，不会落后。
func (a *Adapter) VersionLag() (string, time.Time) { return a.ClientVersion(), time.Time{} }

// 模拟上游的套餐 ID（Plan.Tier）：免费、Pro、Max 三档，默认并发上限 2、5、10。
const (
	PlanPro = "pro"
	PlanMax = "ultra"
)

// Plans 列出模拟上游的套餐。
func (a *Adapter) Plans() []upstream.Plan {
	return []upstream.Plan{
		{ID: upstream.TierFree, Name: "Mock Free", Group: "模拟", Codes: []string{"free"}, Concurrency: 2, Legacy: "free"},
		{ID: PlanPro, Name: "Mock Pro", Group: "模拟", Codes: []string{"pro"}, Concurrency: 5, Legacy: "pro"},
		{ID: PlanMax, Name: "Mock Max", Group: "模拟", Codes: []string{"ultra"}, Concurrency: 10, Legacy: "ultra"},
	}
}

// MaxInputChars 是一条用户消息的文字上限，同 Codex 官方客户端（1 << 20）。
func (a *Adapter) MaxInputChars() int { return 1 << 20 }

// Kinds 列出假上游特有的失败分类。
func (a *Adapter) Kinds() []upstream.Kind { return []upstream.Kind{KindUnsupported} }

// QuotaFromHeader 取假上游在响应头 X-Mock-Quota 里带的额度窗口（整组换掉）。
func (a *Adapter) QuotaFromHeader(h http.Header, _ []upstream.QuotaWindow, _ time.Time) ([]upstream.QuotaWindow, bool) {
	raw := h.Get("X-Mock-Quota")
	if raw == "" {
		return nil, false
	}
	var windows []upstream.QuotaWindow
	if json.Unmarshal([]byte(raw), &windows) != nil {
		return nil, false
	}
	return windows, true
}

// CreditsFromHeader 取假上游在响应头 CreditsHeader 里带的付费点数，CreditsPaidHeader 说明这次是扣点数放行的。
func (a *Adapter) CreditsFromHeader(h http.Header) (*upstream.Credits, bool) {
	raw := h.Get(CreditsHeader)
	if raw == "" {
		return nil, false
	}
	var c upstream.Credits
	if json.Unmarshal([]byte(raw), &c) != nil {
		return nil, false
	}
	return &c, h.Get(CreditsPaidHeader) != ""
}

// Import 认出令牌（整段，或 JSON 写法里的 token），取模型目录和额度作为第一份快照。
func (a *Adapter) Import(ctx context.Context, hc *http.Client, raw, _ string) (*upstream.Imported, error) {
	token := strings.TrimSpace(raw)
	if doc, isDoc, err := parseDocument(raw); err != nil {
		return nil, err
	} else if isDoc {
		token = strings.TrimSpace(doc.Token)
	}
	if token == "" || len(token) > tokenMaxLen || strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return nil, fmt.Errorf("%w：应是一个不含空白的令牌", upstream.ErrInvalidCredential)
	}
	acc := upstream.Account{Identity: token, Credential: token}
	snap, err := a.Refresh(ctx, hc, acc, token, upstream.PartModels|upstream.PartQuota)
	if err != nil {
		return nil, err
	}
	return &upstream.Imported{Identity: token, Credential: token, Hint: MaskToken(token), Snapshot: snap}, nil
}

// MaskToken 只留令牌的前 4 位和后 4 位，用于界面和日志。
func MaskToken(t string) string {
	if len(t) <= 10 {
		return t[:min(len(t), 2)] + "…"
	}
	return t[:4] + "…" + t[len(t)-4:]
}

// Token 返回令牌本身：假上游的令牌不会过期，也不轮换。force 时向假上游刷新一次（/v1/token），回过 401 的令牌
// 刷新也被拒。
func (a *Adapter) Token(ctx context.Context, hc *http.Client, acc upstream.Account, force bool) (upstream.Token, error) {
	if force {
		resp, err := outbound.Post(ctx, hc, a.Base+"/v1/token", nil, func(h http.Header) {
			h.Set("Authorization", "Bearer "+acc.Credential)
		})
		if err != nil {
			return upstream.Token{}, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode/100 != 2 {
			f := a.Classify(resp.StatusCode, resp.Header, raw, time.Now())
			return upstream.Token{}, &f
		}
	}
	return upstream.Token{Access: acc.Credential}, nil
}

// Refresh 取模型目录（/v1/models，每个模型的原始对象就是它的原样对象 Native，响应的 ETag 是目录的版本标记）和额度
// （/v1/quota，带邮箱和套餐）。
func (a *Adapter) Refresh(ctx context.Context, hc *http.Client, _ upstream.Account, token string, what upstream.Parts) (upstream.Snapshot, error) {
	var snap upstream.Snapshot
	if what&upstream.PartModels != 0 {
		var out struct {
			Models []json.RawMessage `json:"models"`
		}
		h, err := a.get(ctx, hc, token, "/v1/models", &out)
		if err != nil {
			return snap, err
		}
		snap.ModelsTag = h.Get("ETag")
		snap.Models = make([]upstream.Model, 0, len(out.Models))
		for _, raw := range out.Models {
			var m upstream.Model
			if err := json.Unmarshal(raw, &m); err != nil {
				return snap, err
			}
			m.Native = raw
			snap.Models = append(snap.Models, m)
		}
	}
	if what&upstream.PartQuota != 0 {
		var out struct {
			Email   string                 `json:"email"`
			Plan    string                 `json:"plan"`
			Tier    string                 `json:"tier"`
			Expires int64                  `json:"expires_at"` // 订阅到期时间（Unix 毫秒），0 为不知道
			Windows []upstream.QuotaWindow `json:"windows"`
			Credits *int                   `json:"reset_credits"` // 可用的重置卡张数，账号没有重置卡时不给
			Paid    *upstream.Credits      `json:"credits"`       // 付费点数，账号没有时不给
		}
		if _, err := a.get(ctx, hc, token, "/v1/quota", &out); err != nil {
			return snap, err
		}
		snap.Email, snap.Plan, snap.Tier = out.Email, out.Plan, out.Tier
		if out.Expires > 0 {
			snap.PlanExpires = time.UnixMilli(out.Expires)
		}
		snap.Quota, snap.ResetCredits, snap.Credits = out.Windows, out.Credits, out.Paid
		if snap.Quota == nil {
			snap.Quota = []upstream.QuotaWindow{}
		}
	}
	return snap, nil
}

// ResetCredits 列出账号的额度重置卡（/v1/reset-credits）。
func (a *Adapter) ResetCredits(ctx context.Context, hc *http.Client, _ upstream.Account, token string) ([]upstream.ResetCredit, int, error) {
	var out struct {
		Credits []struct {
			ID      string `json:"id"`
			Status  string `json:"status"`
			Title   string `json:"title"`
			Granted int64  `json:"granted_at"`
			Expires int64  `json:"expires_at"`
		} `json:"credits"`
		Available int `json:"available"`
	}
	if _, err := a.get(ctx, hc, token, "/v1/reset-credits", &out); err != nil {
		return nil, 0, err
	}
	credits := make([]upstream.ResetCredit, 0, len(out.Credits))
	for _, c := range out.Credits {
		rc := upstream.ResetCredit{ID: c.ID, Status: c.Status, Title: c.Title, GrantedAt: time.UnixMilli(c.Granted)}
		if c.Expires > 0 {
			rc.ExpiresAt = time.UnixMilli(c.Expires)
		}
		credits = append(credits, rc)
	}
	return credits, out.Available, nil
}

// UseResetCredit 用一张额度重置卡（/v1/reset-credits/use）。
func (a *Adapter) UseResetCredit(ctx context.Context, hc *http.Client, _ upstream.Account, token, key, creditID string) (upstream.ResetOutcome, error) {
	body, _ := json.Marshal(map[string]string{"key": key, "credit_id": creditID})
	resp, err := outbound.Post(ctx, hc, a.Base+"/v1/reset-credits/use", body, func(h http.Header) {
		h.Set("Authorization", "Bearer "+token)
		h.Set("Content-Type", "application/json")
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		f := a.Classify(resp.StatusCode, resp.Header, raw, time.Now())
		return "", &f
	}
	var out struct {
		Outcome upstream.ResetOutcome `json:"outcome"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Outcome == "" {
		return "", fmt.Errorf("mock: reset credit response has no outcome")
	}
	return out.Outcome, nil
}

// get 发一个控制面 GET，2xx 时把正文解到 out；非 2xx 返回分好类的 *upstream.Failure。
func (a *Adapter) get(ctx context.Context, hc *http.Client, token, path string, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		f := a.Classify(resp.StatusCode, resp.Header, raw, time.Now())
		return nil, &f
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("mock: decode %s: %w", path, err)
	}
	return resp.Header, nil
}

// SessionStateHeader 是假上游签发的会话状态：每个生成响应都带（值认得出账号），适配回给客户端；客户端带回来时原样
// 转给假上游。演示适配怎么转发客户端的请求头、把上游的响应头回给客户端。
const SessionStateHeader = "X-Mock-Session-State"

// ConversationHeader、WebSocketHeader、WebSocketWaitHeader、WebSocketIdleHeader、ClientWebSocketHeader 是转给假上游的
// 对话标识、WebSocket 开关、建连等待的毫秒数、每个账号的空闲连接上限和客户端是不是 WebSocket（upstream.Request 的同名字段）；NativeHeader 是通用层给的
// 模型原样对象里的 id（upstream.Request.Native，没有时不带）；StripWorkspaceGitHeader 是要去掉工作区 Git 信息
// （upstream.Request.StripWorkspaceGit，关时不带），RepairReasoningHeader 是要去掉上游认不出的推理条目
// （upstream.Request.RepairReasoning，关时不带）。
const (
	NativeHeader          = "X-Mock-Native"
	ConversationHeader    = "X-Mock-Conversation"
	WebSocketHeader       = "X-Mock-Websocket"
	WebSocketWaitHeader   = "X-Mock-Websocket-Wait"
	WebSocketIdleHeader   = "X-Mock-Websocket-Idle"
	ClientWebSocketHeader = "X-Mock-Client-Websocket"
	// StripWorkspaceGitHeader 见上。
	StripWorkspaceGitHeader = "X-Mock-Strip-Workspace-Git"
	// RepairReasoningHeader 见上。
	RepairReasoningHeader = "X-Mock-Repair-Reasoning"
)

// Send 把请求体里的模型换成 req.Model、要求流式，发给假上游；客户端带了会话状态时一起转过去。
func (a *Adapter) Send(ctx context.Context, hc *http.Client, _ upstream.Account, token string, req *upstream.Request) (*upstream.Call, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &body); err != nil || body == nil {
		return nil, fmt.Errorf("mock: request body is not a JSON object")
	}
	body["model"], _ = json.Marshal(req.Model)
	body["stream"] = json.RawMessage("true")
	sent, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, conn, err := outbound.PostConn(ctx, hc, a.Base+"/v1/responses", sent, func(h http.Header) {
		h.Set("Authorization", "Bearer "+token)
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "text/event-stream")
		if v := req.Header.Get(SessionStateHeader); v != "" {
			h.Set(SessionStateHeader, v)
		}
		// 假上游没有长连接，通用层给的对话标识和 WebSocket 开关放进请求头，测试据此核对。
		if req.Conversation != "" {
			h.Set(ConversationHeader, req.Conversation)
		}
		if req.WebSocket {
			h.Set(WebSocketHeader, "1")
			h.Set(WebSocketWaitHeader, strconv.FormatInt(req.WebSocketWait.Milliseconds(), 10))
			h.Set(WebSocketIdleHeader, strconv.Itoa(req.WebSocketIdle))
		}
		if req.ClientWebSocket {
			h.Set(ClientWebSocketHeader, "1")
		}
		if req.StripWorkspaceGit {
			h.Set(StripWorkspaceGitHeader, "1")
		}
		if req.RepairReasoning {
			h.Set(RepairReasoningHeader, "1")
		}
		var native struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(req.Native, &native) == nil && native.ID != "" {
			h.Set(NativeHeader, native.ID)
		}
	})
	if err != nil {
		return nil, err
	}
	call := &upstream.Call{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Conn: conn, HeaderAt: time.Now(),
		RequestID: resp.Header.Get("X-Request-Id"), Body: resp.Body, Sent: sent, ModelsTag: resp.Header.Get(ModelsTagHeader),
		ServedModel: resp.Header.Get(ServedModelHeader)}
	if v := resp.Header.Get(SessionStateHeader); v != "" {
		call.ClientHeader = http.Header{SessionStateHeader: {v}}
	}
	if resp.StatusCode/100 == 2 {
		call.Stream = upstream.NewStream(resp.Body, call.HeaderAt, a.classifyEvent)
		call.Body = call.Stream
	}
	return call, nil
}

// CanImage：套餐名里带 Free 的账号不能生图。
func (a *Adapter) CanImage(plan string) bool {
	return !strings.Contains(strings.ToLower(plan), "free")
}

// ImageModel：没填模型时用 mock-image。
func (a *Adapter) ImageModel() string { return "mock-image" }

// SendImage 把请求体里的模型换成 req.Model，发给假上游的 Images 接口（见 Server.images）。
func (a *Adapter) SendImage(ctx context.Context, hc *http.Client, _ upstream.Account, token string, req *upstream.Request) (*upstream.Call, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &body); err != nil || body == nil {
		return nil, fmt.Errorf("mock: request body is not a JSON object")
	}
	body["model"], _ = json.Marshal(req.Model)
	sent, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	path := "/v1/images/generations"
	if req.Op == upstream.OpImageEdit {
		path = "/v1/images/edits"
	}
	resp, conn, err := outbound.PostConn(ctx, hc, a.Base+path, sent, func(h http.Header) {
		h.Set("Authorization", "Bearer "+token)
		h.Set("Content-Type", "application/json")
		if req.Conversation != "" {
			h.Set(ConversationHeader, req.Conversation)
		}
	})
	if err != nil {
		return nil, err
	}
	return &upstream.Call{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Conn: conn, HeaderAt: time.Now(),
		RequestID: resp.Header.Get("X-Request-Id"), Body: resp.Body, Sent: sent}, nil
}

// errorBody 是假上游的错误体：{"error":{"code","message"}}。
type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Classify 按状态码和错误代码分类。
func (a *Adapter) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Failure {
	var e errorBody
	_ = json.Unmarshal(body, &e)
	msg := e.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	f := upstream.NewFailure(status, classify(status, e.Error.Code), msg, body)
	f.Reason = e.Error.Code
	if d, ok := upstream.RetryAfter(h, now); ok {
		f.ResetAt = now.Add(d)
	}
	switch {
	case f.Kind == KindUnsupported:
		f.Advice = &upstream.Advice{Retry: true}
	case f.Reason == "busy":
		f.Advice = &upstream.Advice{Backoff: &BusyBackoff, Retry: true}
	case f.Reason == "busy_return":
		f.Advice = &upstream.Advice{Backoff: &BusyBackoff}
	}
	return f
}

// BusyBackoff 是假上游暂时忙（Busy 等）时建议的同号退避重试：最多 2 次，10、20 毫秒，上游建议的等待最多接受 2 秒。
var BusyBackoff = upstream.Backoff{Max: 2, Base: 10 * time.Millisecond, Cap: 40 * time.Millisecond, MaxWait: 2 * time.Second}

func classify(status int, code string) upstream.Kind {
	switch {
	case status == http.StatusUnauthorized:
		return upstream.KindUnauthorized
	case status == http.StatusForbidden && code == "account_banned":
		return upstream.KindTOSViolation
	case status == http.StatusForbidden:
		return upstream.KindForbidden
	case code == "usage_limit_reached":
		return upstream.KindQuotaExhausted
	case code == "rate_limit_exceeded":
		return upstream.KindRateLimit
	case status == http.StatusTooManyRequests:
		return upstream.KindModelCapacity
	case code == "unsupported_feature":
		return KindUnsupported
	case status >= 500, status == http.StatusRequestTimeout:
		return upstream.KindServerError
	}
	return upstream.KindClientError
}

// classifyEvent 给流里的错误事件分类：error 事件的 code 和 message 在顶层，response.failed 的在 response.error 里。
func (a *Adapter) classifyEvent(data []byte) upstream.Failure {
	var v struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		Response struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	_ = json.Unmarshal(data, &v)
	code, msg := v.Code, v.Message
	if code == "" {
		code, msg = v.Response.Error.Code, v.Response.Error.Message
	}
	status := http.StatusBadGateway
	switch code {
	case "rate_limit_exceeded", "usage_limit_reached", "server_overloaded":
		status = http.StatusTooManyRequests
	case "server_error":
		status = http.StatusInternalServerError
	case "invalid_request":
		status = http.StatusBadRequest
	}
	f := upstream.NewFailure(status, classify(status, code), msg, data)
	f.Reason = code
	return f
}
