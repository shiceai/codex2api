package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/store"
)

func TestClientSession(t *testing.T) {
	cases := []struct {
		headers     map[string]string
		id, source  string
		explanation string
	}{
		{nil, "", "", "没有会话头"},
		{map[string]string{"X-Claude-Code-Session-Id": " s1 "}, "s1", store.SessionClaudeCode, "Claude Code 主会话"},
		{map[string]string{"X-Claude-Code-Session-Id": "s1", "X-Claude-Code-Agent-Id": "a1"}, "s1/a1", store.SessionClaudeCodeAgent, "子代理单独认"},
		{map[string]string{"X-Session-Id": "user-7"}, "user-7", store.SessionHeader, "通用会话头"},
		{map[string]string{"X-Session-Id": "user-7", "X-Claude-Code-Session-Id": "s1"}, "s1", store.SessionClaudeCode, "Claude Code 的会话头优先"},
		{map[string]string{"X-Claude-Code-Agent-Id": "a1"}, "", "", "只有 agent ID 不算"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		if id, source := clientSession(r); id != c.id || source != c.source {
			t.Errorf("%s：得到 %q %q，应为 %q %q", c.explanation, id, source, c.id, c.source)
		}
	}
}

// Codex CLI 的子线程：会话 ID 和线程 ID 都有且不同时按会话 ID 认对话、记下线程（请求体 client_metadata 里的 turn
// metadata、同名字段，请求头的 turn metadata、Session-Id 和 Thread-Id，用第一处两个都有的）；主对话（两者相同）、
// 客户端带了会话头时不动。
func TestCodexThread(t *testing.T) {
	const root, child = "019b0000-0000-7000-8000-000000000001", "019b0000-0000-7000-8000-000000000002"
	turnMeta := func(session, thread string) string {
		return fmt.Sprintf(`{"session_id":%q,"thread_id":%q,"subagent_kind":"thread_spawn"}`, session, thread)
	}
	cases := []struct {
		name            string
		headers         map[string]string
		body            string
		session, source string
		thread          string
	}{
		{"主对话", map[string]string{"X-Codex-Turn-Metadata": turnMeta(root, root)}, `{"prompt_cache_key":"` + root + `"}`,
			root, store.SessionPromptCacheKey, ""},
		{"请求头的 turn metadata", map[string]string{"X-Codex-Turn-Metadata": turnMeta(root, child)}, `{"prompt_cache_key":"` + root + `"}`,
			root, store.SessionCodexSubagent, child},
		{"WebSocket 请求体里的 turn metadata", nil,
			`{"prompt_cache_key":"guardian:` + root + `","client_metadata":{"x-codex-turn-metadata":` + fmt.Sprintf("%q", turnMeta(root, child)) + `}}`,
			root, store.SessionCodexSubagent, child},
		{"client_metadata 的同名字段", nil, `{"client_metadata":{"session_id":"` + root + `","thread_id":"` + child + `"}}`,
			root, store.SessionCodexSubagent, child},
		{"Session-Id 和 Thread-Id 头", map[string]string{"Session-Id": root, "Thread-Id": child}, `{}`, root, store.SessionCodexSubagent, child},
		{"只有线程 ID", map[string]string{"Thread-Id": child}, `{"prompt_cache_key":"k"}`, "k", store.SessionPromptCacheKey, ""},
		{"会话头优先", map[string]string{"X-Session-Id": "user-7", "X-Codex-Turn-Metadata": turnMeta(root, child)}, `{}`,
			"user-7", store.SessionHeader, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		in := gjson.Parse(c.body)
		req := inboundRequest(r, "m", false)
		withPromptCacheKey(&req, in.Get("prompt_cache_key").String())
		withCodexThread(&req, r.Header, in.Get("client_metadata"))
		if req.Session != c.session || req.SessionSource != c.source || req.Thread != c.thread {
			t.Errorf("%s：得到 %q %q %q，应为 %q %q %q", c.name, req.Session, req.SessionSource, req.Thread, c.session, c.source, c.thread)
		}
	}
}

// 端到端：用量详情的会话一节记下按什么认的对话：Claude Code 的会话头和子代理、通用会话头、请求体的
// prompt_cache_key；都没有时按对话开头的内容。
func TestSessionSourceInUsage(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range auth {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	body := responsesBody("hi")
	reqs := []struct {
		body    string
		headers map[string]string
	}{
		{body, with(map[string]string{"X-Claude-Code-Session-Id": "cc-1"})},
		{body, with(map[string]string{"X-Claude-Code-Session-Id": "cc-1", "X-Claude-Code-Agent-Id": "ag-1"})},
		{body, with(map[string]string{"X-Session-Id": "u-1"})},
		{strings.Replace(body, `"input"`, `"prompt_cache_key":"pk-1","input"`, 1), auth},
		{body, auth},
	}
	for _, q := range reqs {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", q.headers, q.body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%d %s", resp.StatusCode, readBody(resp))
		}
		_ = readBody(resp)
	}
	svc.Close(t.Context()) // 写完排队的用量记录

	var logs struct {
		Records []struct {
			ID int64 `json:"id"`
		} `json:"records"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs", nil, ""), &logs)
	if len(logs.Records) != len(reqs) {
		t.Fatalf("records = %d", len(logs.Records))
	}
	// 列表按时间倒序；没有会话标识的按对话开头的内容。
	want := []string{store.SessionContent, store.SessionPromptCacheKey, store.SessionHeader, store.SessionClaudeCodeAgent, store.SessionClaudeCode}
	for i, rec := range logs.Records {
		var one struct {
			Record struct {
				Detail store.UsageDetail `json:"detail"`
			} `json:"record"`
		}
		decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs/%d", rec.ID), nil, ""), &one)
		a := one.Record.Detail.Affinity
		if a == nil || a.Source != want[i] || a.Result != "new" {
			t.Fatalf("record %d: affinity = %+v, want source %s", i, a, want[i])
		}
	}
}
