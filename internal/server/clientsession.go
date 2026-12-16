package server

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// clientSession 从请求头取客户端给的会话标识，会话粘性优先按它认对话（见 relay.Request.Session）。只认有依据的写法：
//   - Claude Code 每个请求都带 X-Claude-Code-Session-Id（会话的 UUID），子代理另带 X-Claude-Code-Agent-Id
//     （2.1.332 实抓）。子代理单独认对话：并行的子代理挤满并发换号时，不会把主会话记下的账号一起改掉。
//   - X-Session-Id：通用写法，多人共用一个 Key、前面还有一层网关时，可以按人或按会话设置。
//
// 都没有时返回空，由入站从请求体里取（如 Responses 的 prompt_cache_key），再没有就不粘。
func clientSession(r *http.Request) (id, source string) {
	if s := strings.TrimSpace(r.Header.Get("X-Claude-Code-Session-Id")); s != "" {
		if agent := strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Id")); agent != "" {
			return s + "/" + agent, store.SessionClaudeCodeAgent
		}
		return s, store.SessionClaudeCode
	}
	if s := strings.TrimSpace(r.Header.Get("X-Session-Id")); s != "" {
		return s, store.SessionHeader
	}
	return "", ""
}

// withCodexThread 认出官方 Codex CLI 会话里的子线程（子代理、审查等）：请求里的会话 ID 和线程 ID 都有、但不同。
// CLI 0.177.1 离线实抓：主对话的会话 ID、线程 ID 和 prompt_cache_key 相同；子线程的会话 ID、prompt_cache_key 是主对话的，
// 线程 ID 是自己的，另带 x-openai-subagent（collab_spawn、review）和 x-codex-parent-thread-id。认出时按会话 ID 认对话、
// 记下子线程，执行层让它跟着主对话的账号、按自己的线程用上游连接（见 relay.Request.Thread）。客户端带了会话头时以会话头
// 为准，不认。h 是请求头（WebSocket 是升级请求的），meta 是 Responses 请求体（WebSocket 的一个请求）的 client_metadata。
func withCodexThread(req *relay.Request, h http.Header, meta gjson.Result) {
	if req.SessionSource != "" && req.SessionSource != store.SessionPromptCacheKey {
		return
	}
	session, thread := codexThreadIDs(h, meta)
	if session == "" || thread == "" || session == thread {
		return
	}
	req.Session, req.SessionSource, req.Thread = session, store.SessionCodexSubagent, thread
}

// codexThreadIDs 取请求的会话 ID 和线程 ID：依次看请求体 client_metadata 里的 turn metadata 和同名字段（WebSocket 的
// 每个请求带在这里）、X-Codex-Turn-Metadata 头、Session-Id 和 Thread-Id 头，用第一处两个都有的。meta 是请求体的
// client_metadata。
func codexThreadIDs(h http.Header, meta gjson.Result) (session, thread string) {
	turn := func(raw string) [2]string {
		v := gjson.Parse(raw)
		return [2]string{v.Get("session_id").String(), v.Get("thread_id").String()}
	}
	for _, p := range [][2]string{
		turn(meta.Get("x-codex-turn-metadata").String()),
		{meta.Get("session_id").String(), meta.Get("thread_id").String()},
		turn(h.Get("X-Codex-Turn-Metadata")),
		{h.Get("Session-Id"), h.Get("Thread-Id")},
	} {
		if s, t := strings.TrimSpace(p[0]), strings.TrimSpace(p[1]); s != "" && t != "" {
			return s, t
		}
	}
	return "", ""
}
