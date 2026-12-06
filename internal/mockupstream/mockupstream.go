// Package mockupstream 提供一个模拟的 Kiro 上游，用于本机开发和测试：生成接口（event-stream）、额度
// （getUsageLimits）、模型目录（ListAvailableModels）和官方版本元数据。它不代表真实上游的全部行为，只保证核心链路
// 能端到端跑通；测试可以按账号（API Key）编排一串响应（见 Upstream.Script），模拟各种上游错误。联网搜索（/mcp）回两条
// 固定的结果，搜索词含 "noresults" 时回"没有结果"的 JSON-RPC 错误。
//
// 客户端的数据面和控制面基址都指向它（kiro.Options 的 RuntimeBase、ManagementBase），版本元数据地址指向 /metadata。
package mockupstream

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

// Upstream.Script 里的特殊响应：普通 HTTP 状态码按真实上游的错误体返回（见 writeError），下面这些是额外的情形。
const (
	DropConn         = -1   // 直接断开连接（传输失败）
	Suspended        = 4031 // 403 账号被停用
	InvalidKey       = 4032 // 403 Key 无效
	VersionTooOld    = 4033 // 403 版本太旧
	Forbidden        = 4034 // 其它 403
	QuotaExhausted   = 4291 // 429 本月额度用完（MONTHLY_REQUEST_COUNT）
	RateLimited      = 4292 // 429 账号限流（USER_REQUEST_RATE_EXCEEDED），不带 Retry-After
	Capacity         = 4293 // 429 模型容量不足（INSUFFICIENT_MODEL_CAPACITY）
	BadRequest       = 4001 // 400 请求格式不对（Improperly formed request）
	StallStream      = 2001 // 回一个正文事件后不再发数据，直到请求被取消
	MidStreamError   = 2002 // 回一个正文事件后推来限流异常帧
	FirstFrameError  = 2003 // 回 200，第一帧就是限流异常帧
	DropBeforeFrame  = 2004 // 回 200 响应头后、第一帧之前断开
	StallBeforeFrame = 2005 // 回 200 响应头后不发数据，直到请求被取消
	WithTokenUsage   = 2006 // 正常回复，并在 metadataEvent 里带 tokenUsage（含缓存读写）
	DropMidStream    = 2007 // 回一个正文事件后断开连接
)

// DefaultModels 是没单独设置时每个账号的模型目录。
var DefaultModels = []string{"claude-sonnet-4.5", "claude-haiku-4.5", "claude-sonnet-5.5", "claude-opus-5.5"}

// Upstream 是可编程的模拟上游，账号按请求头里的 API Key 区分。零值不可用，用 New 构造。
type Upstream struct {
	mu       sync.Mutex
	script   map[string][]int
	catalogs map[string][]string
	usage    map[string]Usage
	gen      map[string]int
	control  map[string]int
	bodies   map[string]map[string]any
	headers  map[string]http.Header
	failCtl  map[string]int
	searches map[string][]string
	// Version 是 /metadata 返回的当前版本号。
	Version string
	// ControlDelay 是控制面请求（额度、模型目录）回复前先等的时间，测并发刷新用。
	ControlDelay time.Duration
}

// Usage 是一个账号的额度：订阅名、已用和总 credit。
type Usage struct {
	Title       string
	Used, Limit float64
}

// New 构造模拟上游。
func New() *Upstream {
	return &Upstream{script: map[string][]int{}, catalogs: map[string][]string{}, usage: map[string]Usage{},
		gen: map[string]int{}, control: map[string]int{}, bodies: map[string]map[string]any{}, headers: map[string]http.Header{},
		failCtl: map[string]int{}, searches: map[string][]string{},
		Version: "9.9.9"}
}

// Handler 返回一个默认行为的模拟上游（所有 Key 都有效、默认目录和额度）。
func Handler() http.Handler { return New() }

// Script 给账号排一串响应（HTTP 状态码或上面的特殊值），每次生成请求取一个，用完后正常回复。
func (u *Upstream) Script(key string, statuses ...int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.script[key] = append(u.script[key], statuses...)
}

// SetCatalog 设置账号的模型目录。
func (u *Upstream) SetCatalog(key string, models ...string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.catalogs[key] = models
}

// FailControl 让账号的控制面请求（额度、模型目录）都返回这个错误（HTTP 状态码或上面的特殊值），0 恢复正常。
func (u *Upstream) FailControl(key string, status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failCtl[key] = status
}

// SetUsage 设置账号的额度。
func (u *Upstream) SetUsage(key string, usage Usage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.usage[key] = usage
}

// Calls 返回账号的生成请求次数和控制面请求次数。
func (u *Upstream) Calls(key string) (gen, control int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gen[key], u.control[key]
}

// LastBody 返回账号最近一次生成请求的请求体。
func (u *Upstream) LastBody(key string) map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bodies[key]
}

// Searches 返回账号收到的联网搜索的搜索词，按先后顺序。
func (u *Upstream) Searches(key string) []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.searches[key]...)
}

// LastHeader 返回账号最近一次生成请求的请求头。
func (u *Upstream) LastHeader(key string) http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers[key]
}

func (u *Upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/metadata":
		writeJSON(w, http.StatusOK, map[string]any{"currentRelease": u.Version})
	case r.Method == http.MethodPost && r.URL.Path == "/":
		u.generate(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/mcp":
		u.search(w, r)
	case r.URL.Path == "/getUsageLimits":
		u.usageLimits(w, r)
	case r.URL.Path == "/ListAvailableModels":
		u.listModels(w, r)
	default:
		http.NotFound(w, r)
	}
}

// key 取请求头里的 API Key，空 Key 当成无效。
func key(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (u *Upstream) usageLimits(w http.ResponseWriter, r *http.Request) {
	time.Sleep(u.ControlDelay)
	k := key(r)
	if k == "" {
		writeError(w, InvalidKey)
		return
	}
	u.mu.Lock()
	u.control[k]++
	us, ok := u.usage[k]
	fail := u.failCtl[k]
	u.mu.Unlock()
	if fail != 0 {
		writeError(w, fail)
		return
	}
	if !ok {
		us = Usage{Title: "KIRO PRO", Used: 10, Limit: 1000}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"nextDateReset":    1893456000, // 2030-01-01
		"subscriptionInfo": map[string]any{"subscriptionTitle": us.Title},
		"userInfo":         map[string]any{"email": k + "@example.com"},
		"usageBreakdownList": []any{map[string]any{
			"resourceType": "CREDIT", "currentUsageWithPrecision": us.Used, "usageLimitWithPrecision": us.Limit,
		}},
	})
}

func (u *Upstream) listModels(w http.ResponseWriter, r *http.Request) {
	time.Sleep(u.ControlDelay)
	k := key(r)
	if k == "" {
		writeError(w, InvalidKey)
		return
	}
	u.mu.Lock()
	u.control[k]++
	ids, ok := u.catalogs[k]
	fail := u.failCtl[k]
	u.mu.Unlock()
	if fail != 0 {
		writeError(w, fail)
		return
	}
	if !ok {
		ids = DefaultModels
	}
	models := make([]any, 0, len(ids))
	for _, id := range ids {
		models = append(models, map[string]any{"modelId": id, "modelName": id,
			"tokenLimits": map[string]any{"maxInputTokens": 200000, "maxOutputTokens": 64000}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (u *Upstream) generate(w http.ResponseWriter, r *http.Request) {
	k := key(r)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.gen[k]++
	u.bodies[k] = body
	u.headers[k] = r.Header.Clone()
	status := http.StatusOK
	if s := u.script[k]; len(s) > 0 {
		status, u.script[k] = s[0], s[1:]
	}
	u.mu.Unlock()
	if k == "" {
		status = InvalidKey
	}

	text := reply(k, body)
	switch status {
	case http.StatusOK, WithTokenUsage:
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("X-Amzn-Requestid", "req-"+k)
		writeEvents(w, thinkingEvents(body)...)
		first, rest, _ := strings.Cut(text, " ")
		writeEvents(w, event("assistantResponseEvent", map[string]any{"content": first + " "}),
			event("assistantResponseEvent", map[string]any{"content": rest}),
			event("meteringEvent", map[string]any{"unit": "credit", "unitPlural": "credits", "usage": 0.25}),
			event("contextUsageEvent", map[string]any{"contextUsagePercentage": 1.5}))
		if status == WithTokenUsage {
			writeEvents(w, event("metadataEvent", map[string]any{"tokenUsage": map[string]any{
				"uncachedInputTokens": 30, "outputTokens": 7, "cacheReadInputTokens": 20, "cacheWriteInputTokens": 10}}))
		}
	case StallStream:
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		writeEvents(w, event("assistantResponseEvent", map[string]any{"content": text}))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	case MidStreamError, FirstFrameError:
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		if status == MidStreamError {
			writeEvents(w, event("assistantResponseEvent", map[string]any{"content": text}))
		}
		_, _ = w.Write(kiro.EncodeException("ThrottlingException",
			[]byte(`{"message":"Too many requests, please wait before trying again.","reason":"USER_REQUEST_RATE_EXCEEDED"}`)))
	case DropMidStream:
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		writeEvents(w, event("assistantResponseEvent", map[string]any{"content": text}))
		w.(http.Flusher).Flush()
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	case DropBeforeFrame, StallBeforeFrame:
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if status == StallBeforeFrame {
			<-r.Context().Done()
		} else if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	case DropConn:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	default:
		writeError(w, status)
	}
}

// search 回联网搜索：和生成请求共用 Script 里编排的响应（只认 HTTP 状态码和 DropConn）。
func (u *Upstream) search(w http.ResponseWriter, r *http.Request) {
	k := key(r)
	var body struct {
		ID     string `json:"id"`
		Params struct {
			Arguments struct {
				Query string `json:"query"`
			} `json:"arguments"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	query := body.Params.Arguments.Query
	u.mu.Lock()
	u.searches[k] = append(u.searches[k], query)
	status := http.StatusOK
	if s := u.script[k]; len(s) > 0 {
		status, u.script[k] = s[0], s[1:]
	}
	u.mu.Unlock()
	if k == "" {
		status = InvalidKey
	}
	switch {
	case status == DropConn:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	case status != http.StatusOK:
		writeError(w, status)
		return
	case strings.Contains(query, "noresults"):
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": body.ID,
			"error": map[string]any{"code": -32602, "message": "Tool returned no results"}})
		return
	}
	w.Header().Set("X-Amzn-Requestid", "search-"+k)
	results, _ := json.Marshal(map[string]any{
		"results": []any{
			map[string]any{"title": "Result for " + query, "url": "https://example.com/a", "snippet": "First snippet.",
				"publishedDate": 1767225600000, "id": "1", "domain": "example.com"},
			map[string]any{"title": "Docs", "url": "https://docs.example.org/b", "snippet": "Second snippet.",
				"publishedDate": nil, "id": "2", "domain": "docs.example.org"},
		},
		"totalResults": 2, "query": query, "error": "",
	})
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": body.ID,
		"result": map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": string(results)}}}})
}

// reply 是模拟的回复正文：说明是哪个账号、哪个模型答的。
func reply(k string, body map[string]any) string {
	model := ""
	if cs, ok := body["conversationState"].(map[string]any); ok {
		if cm, ok := cs["currentMessage"].(map[string]any); ok {
			if um, ok := cm["userInputMessage"].(map[string]any); ok {
				model, _ = um["modelId"].(string)
			}
		}
	}
	return fmt.Sprintf("Hello from %s (%s).", k, model)
}

// thinkingEvents 在请求带了思考强度时先回一段思考和签名。
func thinkingEvents(body map[string]any) [][]byte {
	if _, ok := body["additionalModelRequestFields"]; !ok {
		return nil
	}
	return [][]byte{
		event("reasoningContentEvent", map[string]any{"text": "Let me think."}),
		event("reasoningContentEvent", map[string]any{"signature": "mock-signature"}),
	}
}

func event(typ string, payload any) []byte {
	raw, _ := json.Marshal(payload)
	return kiro.EncodeEvent(typ, raw)
}

func writeEvents(w io.Writer, frames ...[]byte) {
	for _, f := range frames {
		_, _ = w.Write(f)
	}
}

// writeError 按上游的错误体格式回一个错误（未实抓核对）。
func writeError(w http.ResponseWriter, status int) {
	switch status {
	case Suspended:
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Your account is suspended. We have locked your account."})
	case InvalidKey:
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "The bearer token included in the request is invalid."})
	case VersionTooOld:
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "This version of Kiro is no longer supported", "reason": "FEATURE_NOT_SUPPORTED"})
	case Forbidden:
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "User is not authorized to make this call."})
	case QuotaExhausted:
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "You have reached the limit.", "reason": "MONTHLY_REQUEST_COUNT"})
	case RateLimited:
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Too many requests", "reason": "USER_REQUEST_RATE_EXCEEDED"})
	case Capacity:
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "busy", "reason": "INSUFFICIENT_MODEL_CAPACITY"})
	case BadRequest:
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Improperly formed request."})
	default:
		writeJSON(w, status, map[string]any{"message": "scripted error"})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
