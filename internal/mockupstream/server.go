// Package mockupstream 是开发和测试用的模拟上游：一个实现 upstream.Upstream 的适配（见 Adapter），和它对接的
// 假上游 HTTP 服务（见 Server）。请求真的经过出网层（代理、连接复用、没发出的判断都照常），通用层的测试只依赖它。
//
// 假上游说的是这里自己定的协议（Responses 的事件流、JSON 的额度和模型目录），不代表任何真实上游的请求形态。
// 测试可以按账号（令牌）编排一串响应（见 Server.Script），模拟各种上游错误。
package mockupstream

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Server.Script 里的特殊响应：普通 HTTP 状态码按假上游的错误体返回（见 writeError），下面这些是额外的情形。
const (
	DropConn         = -1   // 直接断开连接（传输失败）
	InvalidToken     = 4011 // 401 令牌无效
	Banned           = 4031 // 403 账号被封
	Forbidden        = 4034 // 其它 403
	QuotaExhausted   = 4291 // 429 额度用完，不带恢复时间
	RateLimited      = 4292 // 429 账号限流，不带 Retry-After
	Capacity         = 4293 // 429 模型容量不足
	BadRequest       = 4001 // 400 请求格式不对
	Unsupported      = 4002 // 400 上游特有的失败：适配建议换号重试、不冷却（见 Adapter.Classify）
	Busy             = 5031 // 503 暂时忙：适配建议同号退避重试（见 BusyBackoff），用完换号、不冷却
	BusyReturn       = 5032 // 503 暂时忙：适配建议同号退避重试，用完把错误返回给客户端、不换号
	BusyRetryAfter   = 5033 // 同 Busy，带 Retry-After: 1（同号按它等）
	BusyLongWait     = 5034 // 同 Busy，带 Retry-After: 600（超过等待上限，不同号重试）
	StallStream      = 2001 // 回一个正文事件后不再发数据，直到请求被取消
	MidStreamError   = 2002 // 回一个正文事件后推来限流错误事件
	FirstFrameError  = 2003 // 回 200，第一个事件就是限流错误事件
	DropBeforeFrame  = 2004 // 回 200 响应头后、第一个事件之前断开
	StallBeforeFrame = 2005 // 回 200 响应头后不发数据，直到请求被取消
	DropMidStream    = 2007 // 回一个正文事件后断开连接
	Incomplete       = 2008 // 回正文后正常结束，但没有 response.completed
)

// DefaultModels 是没单独设置时每个账号的模型目录，第一个是账号检测默认用的。
var DefaultModels = []string{"mock-mini", "mock-standard", "mock-max"}

// Plan 是账号的套餐：显示名、套餐 ID（见 Adapter.Plans）和订阅到期时间（零值为不知道）。
type Plan struct {
	Name, Tier string
	Expires    time.Time
}

// Window 是假上游的一个额度窗口。
type Window struct {
	Name      string
	Models    []string
	Remaining float64
	Reset     time.Time
	Period    time.Duration
}

// DefaultQuota 返回没单独设置时的额度窗口：5 小时窗口剩 90%，每周窗口剩 75%。
func DefaultQuota(now time.Time) []Window {
	return []Window{
		{Name: "5 小时", Remaining: 0.9, Reset: now.Add(3 * time.Hour).Truncate(time.Second), Period: 5 * time.Hour},
		{Name: "每周", Remaining: 0.75, Reset: now.Add(4 * 24 * time.Hour).Truncate(time.Second), Period: 7 * 24 * time.Hour},
	}
}

// Server 是可编程的假上游，账号按请求头里的令牌区分。零值不可用，用 NewServer 构造。
type Server struct {
	mu       sync.Mutex
	script   map[string][]int
	catalogs map[string][]string
	// modelsTag 为 true 时生成响应带目录的版本标记（见 ReportModelsTag）。
	modelsTag bool
	quota     map[string][]Window
	// headerQuota 是在生成请求的响应头里带的额度窗口（X-Mock-Quota，见 SetHeaderQuota）。
	headerQuota map[string][]Window
	plans       map[string]Plan
	gen         map[string]int
	control     map[string]int
	bodies      map[string]map[string]any
	headers     map[string]http.Header
	failCtl     map[string]int
	// revoked 是生成请求回过 401 的令牌：刷新（/v1/token）也被拒，像上游作废了的凭据。
	revoked map[string]bool
	// codes 是登录发出、还没换过的授权码，nextLogin 是下一次登录的账号（见 NextLogin）。
	codes     map[string]oauthCode
	nextLogin string
	seq       int
	// clientVersion 是官方客户端的最新版本（/v1/client-version），空时这个接口回 503（见 SetClientVersion）。
	clientVersion string
	// credits 是账号的额度重置卡（见 SetResetCredits），没设的账号没有重置卡；redeemed 是用过的幂等键（令牌 + 键）
	// 和它用掉的卡。
	credits  map[string][]ResetCredit
	redeemed map[string]string
	// served 是账号的生成响应报的实际模型（见 SetServedModel），removed 是响应里报删掉的推理的原因（见 SetReasoningRemoved）。
	served  map[string]string
	removed map[string][]string
	// paid 是账号的付费点数（见 SetPaidCredits），没设的账号额度接口和生成响应都不报点数。
	paid map[string]PaidCredits
	// tools 是账号排着的工具调用（见 CallTools），每次正常回复的生成请求取一组。
	tools map[string][][]ToolCall
	// ControlDelay 是控制面请求（额度、模型目录）回复前先等的时间，测并发刷新用。
	ControlDelay time.Duration
}

// PaidCredits 是假上游账号的付费点数（同 upstream.Credits 的 JSON）：额度接口报它，生成请求（任何状态码）的响应头
// CreditsHeader 里也带它；Spent 为 true 时生成响应还带 CreditsPaidHeader，表示这次是扣点数放行的。
type PaidCredits struct {
	Usable    bool   `json:"usable"`
	Unlimited bool   `json:"unlimited,omitempty"`
	Balance   string `json:"balance,omitempty"`
	Spent     bool   `json:"-"`
}

// 付费点数在生成响应头里的形态（见 PaidCredits）。
const (
	CreditsHeader     = "X-Mock-Credits"
	CreditsPaidHeader = "X-Mock-Credits-Paid"
)

// SetPaidCredits 设置账号的付费点数（见 PaidCredits）。
func (s *Server) SetPaidCredits(token string, c PaidCredits) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paid[token] = c
}

// ResetCredit 是假上游的一张额度重置卡：Status 是 available、redeeming、redeemed（同 upstream.ResetCredit*），
// Expires 零值为不过期。
type ResetCredit struct {
	ID, Status, Title string
	Granted, Expires  time.Time
}

// NewServer 构造假上游。
func NewServer() *Server {
	return &Server{script: map[string][]int{}, catalogs: map[string][]string{}, quota: map[string][]Window{},
		headerQuota: map[string][]Window{},
		plans:       map[string]Plan{}, gen: map[string]int{}, control: map[string]int{}, bodies: map[string]map[string]any{},
		headers: map[string]http.Header{}, failCtl: map[string]int{}, revoked: map[string]bool{}, codes: map[string]oauthCode{},
		clientVersion: DefaultClientVersion, credits: map[string][]ResetCredit{}, redeemed: map[string]string{},
		served: map[string]string{}, removed: map[string][]string{}, paid: map[string]PaidCredits{},
		tools: map[string][][]ToolCall{}}
}

// DefaultClientVersion 是假上游默认给的官方客户端最新版本。带 mock- 前缀，开发库换接真实上游时不会被当成官方版本。
const DefaultClientVersion = "mock-1.0.0"

// SetClientVersion 设置官方客户端的最新版本（/v1/client-version），空串让这个接口回 503。
func (s *Server) SetClientVersion(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clientVersion = v
}

// latestClientVersion 回官方客户端的最新版本。
func (s *Server) latestClientVersion(w http.ResponseWriter) {
	s.mu.Lock()
	v := s.clientVersion
	s.mu.Unlock()
	if v == "" {
		http.Error(w, "version service unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"version": v})
}

// oauthCode 是一个授权码：登录时的 PKCE challenge 和换到的令牌。
type oauthCode struct {
	challenge, token string
}

// NextLogin 指定下一次登录（授权页）登录的账号令牌；不指定时每次登录一个新账号（oauth_序号）。
func (s *Server) NextLogin(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextLogin = token
}

// ToolCall 是假上游回复里的一次函数调用。
type ToolCall struct {
	Name      string
	Arguments string // JSON 文本
}

// CallTools 给账号排一次回复：下一个正常回复的生成请求不回正文，按顺序回这些函数调用（逐个发 output_item.added、
// 参数的 delta 和 done、output_item.done，response.completed 的输出是这些调用）。调用 ID 是 call_mock_<序号>_<下标>。
func (s *Server) CallTools(token string, calls ...ToolCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools[token] = append(s.tools[token], calls)
}

// Script 给账号排一串响应（HTTP 状态码或上面的特殊值），每次生成请求取一个，用完后正常回复。
func (s *Server) Script(token string, statuses ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script[token] = append(s.script[token], statuses...)
}

// ModelsTagHeader 是生成响应里的模型目录版本标记：和取目录时响应的 ETag 一样，按账号当前的目录算（见 catalogTag），
// 测试改了目录后，下一个生成响应就报新的标记。ReportModelsTag 之后才报（报了通用层会刷新目录，别的测试不要它）。
const ModelsTagHeader = "X-Models-Etag"

// ReportModelsTag 让生成响应带上模型目录的版本标记（ModelsTagHeader）。
func (s *Server) ReportModelsTag() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelsTag = true
}

// catalogTag 是模型目录的版本标记。
func catalogTag(ids []string) string {
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return fmt.Sprintf("W/\"%x\"", sum[:8])
}

// catalogFor 返回账号的模型目录，没设置时是 DefaultModels。调用方持有 s.mu。
func (s *Server) catalogFor(token string) []string {
	if ids, ok := s.catalogs[token]; ok {
		return ids
	}
	return DefaultModels
}

// SetCatalog 设置账号的模型目录。
func (s *Server) SetCatalog(token string, models ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catalogs[token] = models
}

// SetQuota 设置账号的额度窗口。
func (s *Server) SetQuota(token string, windows ...Window) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quota[token] = windows
}

// SetHeaderQuota 让账号的生成请求（任何状态码）在响应头 X-Mock-Quota 里带上这些额度窗口（JSON，同额度接口），
// 测被动更新额度用。不设时不带。
func (s *Server) SetHeaderQuota(token string, windows ...Window) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headerQuota[token] = windows
}

// ServedModelHeader 是生成响应头里上游报的实际模型（见 SetServedModel）。
const ServedModelHeader = "X-Mock-Served-Model"

// SetServedModel 让账号的生成响应在 ServedModelHeader 里报实际用的模型（和请求的不同就是改派了），空串时不报。
func (s *Server) SetServedModel(token, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.served[token] = model
}

// SetReasoningRemoved 让账号的 response.completed 在 input_transformations 里报删掉了推理，每个原因一条。
func (s *Server) SetReasoningRemoved(token string, reasons ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed[token] = reasons
}

// SetPlan 设置账号的套餐。
func (s *Server) SetPlan(token string, p Plan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plans[token] = p
}

// SetResetCredits 设置账号的额度重置卡：额度接口报可用张数，重置卡接口列出它们、能用掉一张（把额度窗口都回满）。
// 不设时账号没有重置卡（额度接口不报张数）。
func (s *Server) SetResetCredits(token string, credits ...ResetCredit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credits[token] = credits
}

// availableCredits 是账号可用的重置卡张数，没设重置卡时 ok 为 false。调用方持有 s.mu。
func (s *Server) availableCredits(token string) (n int, ok bool) {
	credits, ok := s.credits[token]
	for _, c := range credits {
		if c.Status == "available" {
			n++
		}
	}
	return n, ok
}

// FailControl 让账号的控制面请求（额度、模型目录）都返回这个错误（HTTP 状态码或上面的特殊值），0 恢复正常。
func (s *Server) FailControl(token string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failCtl[token] = status
}

// Calls 返回账号的生成请求次数和控制面请求次数。
func (s *Server) Calls(token string) (gen, control int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen[token], s.control[token]
}

// LastBody 返回账号最近一次生成请求的请求体。
func (s *Server) LastBody(token string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[token]
}

// LastHeader 返回账号最近一次生成请求的请求头。
func (s *Server) LastHeader(token string) http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[token]
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
		s.generate(w, r)
	case r.Method == http.MethodPost && (r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits"):
		s.images(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/quota":
		s.quotaInfo(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		s.listModels(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/token":
		s.refreshToken(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/oauth/authorize":
		s.authorize(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
		s.exchangeCode(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/client-version":
		s.latestClientVersion(w)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/reset-credits":
		s.listResetCredits(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/reset-credits/use":
		s.useResetCredit(w, r)
	default:
		http.NotFound(w, r)
	}
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// control 记一次控制面请求，返回要回的错误（0 为正常）。
func (s *Server) controlCall(token string) int {
	time.Sleep(s.ControlDelay)
	if token == "" {
		return InvalidToken
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.control[token]++
	return s.failCtl[token]
}

func (s *Server) quotaInfo(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if fail := s.controlCall(token); fail != 0 {
		writeError(w, fail)
		return
	}
	s.mu.Lock()
	windows, ok := s.quota[token]
	plan, hasPlan := s.plans[token]
	credits, hasCredits := s.availableCredits(token)
	paid, hasPaid := s.paid[token]
	s.mu.Unlock()
	if !ok {
		windows = DefaultQuota(time.Now())
	}
	if !hasPlan {
		plan = Plan{Name: "Mock Pro", Tier: PlanPro}
	}
	var expires int64
	if !plan.Expires.IsZero() {
		expires = plan.Expires.UnixMilli()
	}
	out := map[string]any{"email": token + "@example.com", "plan": plan.Name, "tier": plan.Tier,
		"expires_at": expires, "windows": windowList(windows)}
	if hasCredits {
		out["reset_credits"] = credits
	}
	if hasPaid {
		out["credits"] = paid
	}
	writeJSON(w, http.StatusOK, out)
}

// listResetCredits 列出账号的额度重置卡：{"credits":[{id,status,title,granted_at,expires_at}],"available":n}，
// 时间是 Unix 毫秒（0 为没有）。
func (s *Server) listResetCredits(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if fail := s.controlCall(token); fail != 0 {
		writeError(w, fail)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]map[string]any, 0, len(s.credits[token]))
	for _, c := range s.credits[token] {
		item := map[string]any{"id": c.ID, "status": c.Status, "title": c.Title, "granted_at": c.Granted.UnixMilli(), "expires_at": int64(0)}
		if !c.Expires.IsZero() {
			item["expires_at"] = c.Expires.UnixMilli()
		}
		list = append(list, item)
	}
	n, _ := s.availableCredits(token)
	writeJSON(w, http.StatusOK, map[string]any{"credits": list, "available": n})
}

// useResetCredit 用一张卡（请求体 {"key","credit_id"}，credit_id 为空时用第一张可用的），回 {"outcome":…}：
// 同一个键用过的回 already_redeemed；额度窗口都是满的回 nothing_to_reset（卡不扣）；没有可用的（或指定的卡不可用）
// 回 no_credit；否则卡记成已用、额度窗口都回满，回 reset。
func (s *Server) useResetCredit(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if fail := s.controlCall(token); fail != 0 {
		writeError(w, fail)
		return
	}
	var req struct {
		Key      string `json:"key"`
		CreditID string `json:"credit_id"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.Key == "" {
		writeError(w, BadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcome := func(v string) { writeJSON(w, http.StatusOK, map[string]string{"outcome": v}) }
	if _, used := s.redeemed[token+"\x00"+req.Key]; used {
		outcome("already_redeemed")
		return
	}
	credits := s.credits[token]
	i := -1
	for j, c := range credits {
		if c.Status == "available" && (req.CreditID == "" || c.ID == req.CreditID) {
			i = j
			break
		}
	}
	if i < 0 {
		outcome("no_credit")
		return
	}
	windows, ok := s.quota[token]
	if !ok {
		windows = DefaultQuota(time.Now())
	}
	used := false
	for _, win := range windows {
		used = used || win.Remaining < 1
	}
	if !used {
		outcome("nothing_to_reset")
		return
	}
	full := make([]Window, len(windows))
	for j, win := range windows {
		win.Remaining = 1
		full[j] = win
	}
	s.quota[token] = full
	credits[i].Status = "redeemed"
	s.redeemed[token+"\x00"+req.Key] = credits[i].ID
	outcome("reset")
}

// windowList 是额度窗口在额度接口和 X-Mock-Quota 里的形态（同 upstream.QuotaWindow 的 JSON）。
func windowList(windows []Window) []map[string]any {
	list := make([]map[string]any, 0, len(windows))
	for _, win := range windows {
		item := map[string]any{"name": win.Name, "remaining": win.Remaining, "period_ms": win.Period.Milliseconds()}
		if len(win.Models) > 0 {
			item["models"] = win.Models
		}
		if !win.Reset.IsZero() {
			item["reset_at"] = win.Reset.UnixMilli()
		}
		list = append(list, item)
	}
	return list
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if fail := s.controlCall(token); fail != 0 {
		writeError(w, fail)
		return
	}
	s.mu.Lock()
	ids := s.catalogFor(token)
	s.mu.Unlock()
	w.Header().Set("ETag", catalogTag(ids))
	models := make([]any, 0, len(ids))
	for _, id := range ids {
		// slug、visibility 是 Codex 模型目录格式里的字段（适配把整个对象当原样对象）。
		m := map[string]any{"id": id, "name": id, "max_input_tokens": 200000, "max_output_tokens": 64000,
			"slug": id, "visibility": "list"}
		if id == "mock-standard" { // 只有它声明推理强度档位（测按档位换强度）
			m["efforts"] = []string{"low", "medium", "high"}
		}
		if id == "mock-max" { // 只有它声明能收音频（测视频读取）
			m["inputs"] = []string{"text", "image", "audio"}
		}
		models = append(models, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (s *Server) generate(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.gen[token]++
	s.bodies[token] = body
	s.headers[token] = r.Header.Clone()
	s.seq++
	seq := s.seq
	status := http.StatusOK
	if list := s.script[token]; len(list) > 0 {
		status, s.script[token] = list[0], list[1:]
	}
	if status == InvalidToken {
		s.revoked[token] = true
	}
	hq, hasHQ := s.headerQuota[token]
	paid, hasPaid := s.paid[token]
	served, removed := s.served[token], s.removed[token]
	var calls []ToolCall
	if status == http.StatusOK && len(s.tools[token]) > 0 {
		calls, s.tools[token] = s.tools[token][0], s.tools[token][1:]
	}
	tag := ""
	if s.modelsTag {
		tag = catalogTag(s.catalogFor(token))
	}
	s.mu.Unlock()
	if tag != "" {
		w.Header().Set(ModelsTagHeader, tag)
	}
	if hasHQ {
		raw, _ := json.Marshal(windowList(hq))
		w.Header().Set("X-Mock-Quota", string(raw))
	}
	if hasPaid {
		raw, _ := json.Marshal(paid)
		w.Header().Set(CreditsHeader, string(raw))
		if paid.Spent {
			w.Header().Set(CreditsPaidHeader, "1")
		}
	}
	w.Header().Set(SessionStateHeader, "state-"+token)
	if served != "" {
		w.Header().Set(ServedModelHeader, served)
	}
	if token == "" {
		status = InvalidToken
	}

	model, _ := body["model"].(string)
	_, reasoning := body["reasoning"]
	text := fmt.Sprintf("Hello from %s (%s).", token, model)
	ev := newEvents(w, fmt.Sprintf("resp_mock_%d", seq), model)
	ev.removed = removed
	switch status {
	case http.StatusOK:
		ev.start()
		if len(calls) > 0 {
			ev.toolCalls(seq, calls)
			break
		}
		if reasoning {
			ev.send("response.reasoning_summary_text.delta", map[string]any{"item_id": "rs_mock", "output_index": 0,
				"summary_index": 0, "delta": "Let me think."})
		}
		first, rest, _ := strings.Cut(text, " ")
		ev.text(first + " ")
		ev.text(rest)
		ev.completed(text, reasoning)
	case Incomplete:
		ev.start()
		ev.text(text)
	case StallStream:
		ev.start()
		ev.text(text)
		ev.flush()
		<-r.Context().Done()
	case MidStreamError, FirstFrameError:
		if status == MidStreamError {
			ev.start()
			ev.text(text)
		} else {
			ev.header()
		}
		ev.send("error", map[string]any{"code": "rate_limit_exceeded", "message": "Too many requests, slow down."})
	case DropMidStream:
		ev.start()
		ev.text(text)
		ev.flush()
		hijackClose(w)
	case DropBeforeFrame, StallBeforeFrame:
		ev.header()
		ev.flush()
		if status == StallBeforeFrame {
			<-r.Context().Done()
		} else {
			hijackClose(w)
		}
	case DropConn:
		hijackClose(w)
	default:
		writeError(w, status)
	}
}

// ImagePNG 是假上游生图回的图片（1×1 的 PNG，base64）。
const ImagePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// ImageUsage 是假上游生图回的用量：输入 50（其中图片 40）、输出 1056。
var ImageUsage = map[string]any{"input_tokens": 50, "input_tokens_details": map[string]any{"image_tokens": 40, "text_tokens": 10},
	"output_tokens": 1056, "total_tokens": 1106}

// images 是生图、改图（/v1/images/generations、/v1/images/edits）：回一张图（ImagePNG）和用量（ImageUsage），算一次
// 生成请求。Script 的编排同生成，认普通状态码、DropConn 和 DropMidStream（回响应头和一部分响应体后断开）。
func (s *Server) images(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.gen[token]++
	s.bodies[token] = body
	s.headers[token] = r.Header.Clone()
	status := http.StatusOK
	if list := s.script[token]; len(list) > 0 {
		status, s.script[token] = list[0], list[1:]
	}
	if status == InvalidToken {
		s.revoked[token] = true
	}
	s.mu.Unlock()
	if token == "" {
		status = InvalidToken
	}
	switch status {
	case http.StatusOK:
		writeJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": []any{map[string]any{"b64_json": ImagePNG}},
			"background": "opaque", "quality": "medium", "size": "1024x1536", "usage": ImageUsage})
	case DropMidStream:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"`))
		w.(http.Flusher).Flush()
		hijackClose(w)
	case DropConn:
		hijackClose(w)
	default:
		writeError(w, status)
	}
}

func hijackClose(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

// events 写 Responses 的事件流。
type events struct {
	w       http.ResponseWriter
	id      string
	model   string
	started bool
	// removed 是 response.completed 的 input_transformations 里报删掉的推理的原因。
	removed []string
}

func newEvents(w http.ResponseWriter, id, model string) *events {
	return &events{w: w, id: id, model: model}
}

func (e *events) header() {
	if e.started {
		return
	}
	e.started = true
	e.w.Header().Set("Content-Type", "text/event-stream")
	e.w.Header().Set("X-Request-Id", e.id)
	e.w.WriteHeader(http.StatusOK)
}

func (e *events) flush() { e.w.(http.Flusher).Flush() }

func (e *events) send(typ string, data map[string]any) {
	e.header()
	data["type"] = typ
	raw, _ := json.Marshal(data)
	fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", typ, raw)
}

func (e *events) response(status string) map[string]any {
	return map[string]any{"id": e.id, "object": "response", "model": e.model, "status": status, "output": []any{}}
}

func (e *events) start() {
	e.send("response.created", map[string]any{"response": e.response("in_progress")})
}

func (e *events) text(delta string) {
	e.send("response.output_text.delta", map[string]any{"item_id": "msg_mock", "output_index": 0, "content_index": 0,
		"delta": delta})
}

// toolCalls 逐个发函数调用，再发 response.completed（输出是这些调用，用量同 completed）。
func (e *events) toolCalls(seq int, calls []ToolCall) {
	output := make([]any, 0, len(calls))
	for i, c := range calls {
		id := fmt.Sprintf("fc_mock_%d_%d", seq, i)
		item := map[string]any{"type": "function_call", "id": id, "status": "in_progress", "name": c.Name,
			"call_id": fmt.Sprintf("call_mock_%d_%d", seq, i), "arguments": ""}
		e.send("response.output_item.added", map[string]any{"output_index": i, "item": item})
		e.send("response.function_call_arguments.delta", map[string]any{"output_index": i, "item_id": id, "delta": c.Arguments})
		e.send("response.function_call_arguments.done", map[string]any{"output_index": i, "item_id": id, "arguments": c.Arguments})
		done := map[string]any{}
		for k, v := range item {
			done[k] = v
		}
		done["status"], done["arguments"] = "completed", c.Arguments
		e.send("response.output_item.done", map[string]any{"output_index": i, "item": done})
		output = append(output, done)
	}
	resp := e.response("completed")
	resp["output"] = output
	resp["usage"] = map[string]any{"input_tokens": 30, "input_tokens_details": map[string]any{"cached_tokens": 20},
		"output_tokens": 7, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": 37}
	e.send("response.completed", map[string]any{"response": resp})
}

// completed 发 response.completed：输出是整段正文，用量固定（输入 30，其中读缓存 20；输出 7，要思考时其中 3 是思考）。
func (e *events) completed(text string, reasoning bool) {
	resp := e.response("completed")
	resp["output"] = []any{map[string]any{"type": "message", "id": "msg_mock", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}}
	var thoughts int64
	if reasoning {
		thoughts = 3
	}
	resp["usage"] = map[string]any{
		"input_tokens": 30, "input_tokens_details": map[string]any{"cached_tokens": 20, "cache_write_tokens": 0,
			"cache_write_tokens_details": map[string]any{"ttl_30m_tokens": 0, "ttl_12h_tokens": 0}},
		"output_tokens": 7, "output_tokens_details": map[string]any{"reasoning_tokens": thoughts},
		"total_tokens": 37,
	}
	if len(e.removed) > 0 {
		var ts []any
		for _, r := range e.removed {
			ts = append(ts, map[string]any{"type": "reasoning", "action": "removed", "reason": r})
		}
		resp["input_transformations"] = ts
	}
	e.send("response.completed", map[string]any{"response": resp})
}

// refreshToken 是假的令牌刷新：回过 401 的令牌刷新也被拒，其余照常（令牌不变）。
func (s *Server) refreshToken(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	s.mu.Lock()
	revoked := s.revoked[token]
	s.mu.Unlock()
	if token == "" || revoked {
		writeError(w, InvalidToken)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": token})
}

// authorize 是假上游的授权页：不用登录，直接跳回 redirect_uri，带上授权码和 state。
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || redirect.Host == "" || q.Get("state") == "" || q.Get("code_challenge") == "" {
		writeError(w, BadRequest)
		return
	}
	s.mu.Lock()
	s.seq++
	code := fmt.Sprintf("code_%d", s.seq)
	token := s.nextLogin
	if token == "" {
		token = fmt.Sprintf("oauth_%d", s.seq)
	}
	s.nextLogin = ""
	s.codes[code] = oauthCode{challenge: q.Get("code_challenge"), token: token}
	s.mu.Unlock()
	redirect.RawQuery = url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

// exchangeCode 用授权码换令牌（{"code","code_verifier"}）：授权码只能用一次，verifier 要和登录时的 challenge 对上。
func (s *Server) exchangeCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string `json:"code"`
		Verifier string `json:"code_verifier"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	c, ok := s.codes[req.Code]
	delete(s.codes, req.Code)
	s.mu.Unlock()
	sum := sha256.Sum256([]byte(req.Verifier))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "invalid_grant", "message": "Invalid authorization code."}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": c.token})
}

// writeError 按假上游的错误体格式回一个错误：{"error":{"code","message"}}。
func writeError(w http.ResponseWriter, status int) {
	code, msg := "", "scripted error"
	switch status {
	case InvalidToken:
		status, code, msg = http.StatusUnauthorized, "invalid_token", "The access token is invalid."
	case Banned:
		status, code, msg = http.StatusForbidden, "account_banned", "This account has been banned."
	case Forbidden:
		status, code, msg = http.StatusForbidden, "forbidden", "You are not allowed to make this request."
	case QuotaExhausted:
		status, code, msg = http.StatusTooManyRequests, "usage_limit_reached", "You have reached your usage limit."
	case RateLimited:
		status, code, msg = http.StatusTooManyRequests, "rate_limit_exceeded", "Too many requests, slow down."
	case Capacity:
		status, code, msg = http.StatusTooManyRequests, "server_overloaded", "The model is overloaded."
	case BadRequest:
		status, code, msg = http.StatusBadRequest, "invalid_request", "Improperly formed request."
	case Unsupported:
		status, code, msg = http.StatusBadRequest, "unsupported_feature", "This account does not support the feature."
	case Busy, BusyRetryAfter, BusyLongWait:
		if status == BusyRetryAfter {
			w.Header().Set("Retry-After", "1")
		} else if status == BusyLongWait {
			w.Header().Set("Retry-After", "600")
		}
		status, code, msg = http.StatusServiceUnavailable, "busy", "The upstream is busy."
	case BusyReturn:
		status, code, msg = http.StatusServiceUnavailable, "busy_return", "The upstream is busy."
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
