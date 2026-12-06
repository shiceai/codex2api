package kiro

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func searchRequest(t *testing.T, body string) *MessagesRequest {
	t.Helper()
	req, err := ParseMessagesRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// 只有联网搜索工具、tool_choice 允许、最后一条用户消息有文字时才是单独的搜索请求；搜索词去掉 Claude Code 的前缀。
func TestDetectWebSearch(t *testing.T) {
	const tool = `{"type":"web_search_20250305","name":"web_search","max_uses":8,"allowed_domains":["https://Go.dev/","",
		"example.com/blog"],"blocked_domains":[" spam.com "]}`
	for _, c := range []struct {
		name, body, want string
	}{
		{"claude code", `{"model":"m","tools":[` + tool + `],"messages":[{"role":"user","content":"Perform a web search for the query: go 1.27 release"}]}`, "go 1.27 release"},
		{"plain text", `{"model":"m","tools":[{"type":"web_search_20260209","name":"web_search"}],"messages":[{"role":"user","content":[{"type":"text","text":"weather"},{"type":"text","text":"paris"}]}]}`, "weather\nparis"},
		{"last user", `{"model":"m","tools":[` + tool + `],"messages":[{"role":"user","content":"old"},{"role":"assistant","content":"ok"},{"role":"user","content":"new"}]}`, "new"},
		{"tool choice tool", `{"model":"m","tools":[` + tool + `],"tool_choice":{"type":"tool","name":"web_search"},"messages":[{"role":"user","content":"q"}]}`, "q"},
		{"mixed tools", `{"model":"m","tools":[` + tool + `,{"name":"Bash","input_schema":{}}],"messages":[{"role":"user","content":"q"}]}`, ""},
		{"no tools", `{"model":"m","messages":[{"role":"user","content":"q"}]}`, ""},
		{"custom named web_search", `{"model":"m","tools":[{"name":"web_search","input_schema":{}}],"messages":[{"role":"user","content":"q"}]}`, ""},
		{"tool choice none", `{"model":"m","tools":[` + tool + `],"tool_choice":{"type":"none"},"messages":[{"role":"user","content":"q"}]}`, ""},
		{"empty query", `{"model":"m","tools":[` + tool + `],"messages":[{"role":"user","content":"Perform a web search for the query: "}]}`, ""},
	} {
		ws := detectWebSearch(searchRequest(t, c.body))
		got := ""
		if ws != nil {
			got = ws.Query
		}
		if got != c.want {
			t.Errorf("%s: query %q, want %q", c.name, got, c.want)
		}
	}
	ws := detectWebSearch(searchRequest(t, `{"model":"m","tools":[`+tool+`],"messages":[{"role":"user","content":"q"}]}`))
	if strings.Join(ws.Allowed, ",") != "go.dev,example.com/blog" || strings.Join(ws.Blocked, ",") != "spam.com" {
		t.Fatalf("domains: %+v", ws)
	}
	if got := ws.upstreamQuery(); got != "q site:go.dev OR site:example.com/blog -site:spam.com" {
		t.Fatalf("upstream query: %q", got)
	}
}

// 允许的网站含子域名，带路径时还要路径前缀相同；屏蔽的优先。
func TestWebSearchKeeps(t *testing.T) {
	ws := &WebSearch{Allowed: []string{"go.dev", "example.com/blog"}, Blocked: []string{"pkg.go.dev"}}
	for url, want := range map[string]bool{
		"https://go.dev/doc":              true,
		"https://tour.go.dev/":            true,
		"https://pkg.go.dev/net/http":     false, // 屏蔽
		"https://notgo.dev/":              false,
		"https://example.com/blog/post-1": true,
		"https://example.com/about":       false,
		"https://other.org/":              false,
	} {
		if got := ws.keeps(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
	if !(&WebSearch{}).keeps("https://any.org/") || !(&WebSearch{Blocked: []string{"spam.com"}}).keeps("https://ok.com/") {
		t.Fatal("no allow list should keep other sites")
	}
}

func TestParseSearchResults(t *testing.T) {
	ok := `{"jsonrpc":"2.0","result":{"isError":false,"content":[{"type":"text","text":"{\"results\":[{\"title\":\"T\",\"url\":\"https://a.com\",\"snippet\":\"S\",\"publishedDate\":1767225600000},{\"title\":\"U\",\"url\":\"https://b.com\",\"publishedDate\":null}],\"totalResults\":2,\"error\":\"\"}"}]}}`
	res, err := parseSearchResults([]byte(ok))
	if err != nil || len(res) != 2 || res[0].Title != "T" || *res[0].PublishedDate != 1767225600000 || res[1].PublishedDate != nil {
		t.Fatalf("ok: %+v %v", res, err)
	}
	if res, err := parseSearchResults([]byte(`{"error":{"code":-32602,"message":"Tool returned no results"}}`)); err != nil || len(res) != 0 {
		t.Fatalf("no results: %+v %v", res, err)
	}
	for name, raw := range map[string]string{
		"rpc error": `{"error":{"code":-32000,"message":"boom"}}`,
		"is error":  `{"result":{"isError":true,"content":[{"type":"text","text":"bad query"}]}}`,
		"not json":  `<html>`,
		"no result": `{}`,
		"bad text":  `{"result":{"content":[{"type":"text","text":"oops"}]}}`,
	} {
		if _, err := parseSearchResults([]byte(raw)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// mcpUpstream 起一个假的 /mcp：回 status 和 body，记下请求头和请求体。
func mcpUpstream(t *testing.T, status int, body string) (*Client, *http.Header, *mcpRequest) {
	t.Helper()
	var gotHeader http.Header
	var got mcpRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Requestid", "rid-1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewClient(Options{RuntimeBase: srv.URL}), &gotHeader, &got
}

const mcpTwoResults = `{"jsonrpc":"2.0","result":{"isError":false,"content":[{"type":"text","text":"{\"results\":[{\"title\":\"Go 1.27\",\"url\":\"https://go.dev/doc/go1.27\",\"snippet\":\"Release\\nnotes.\",\"publishedDate\":1767225600000},{\"title\":\"Other\",\"url\":\"https://other.org/x\",\"snippet\":\"x\",\"publishedDate\":null}],\"error\":\"\"}"}]}}`

func TestClientWebSearch(t *testing.T) {
	c, header, sent := mcpUpstream(t, http.StatusOK, mcpTwoResults)
	in := searchRequest(t, `{"model":"claude-sonnet-4-5","tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["go.dev"]}],
		"messages":[{"role":"user","content":"Perform a web search for the query: go release"}]}`)
	req, err := BuildRequest(in)
	if err != nil || req.WebSearch == nil {
		t.Fatalf("build: %v %+v", err, req)
	}
	cred := Credential{APIKey: "ksk_test"}
	resp, payload, err := c.WebSearch(context.Background(), "", cred, req, false)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("search: %v %+v", err, resp)
	}
	if sent.Method != "tools/call" || sent.Params.Name != "web_search" || sent.Params.Arguments.Query != "go release site:go.dev" ||
		!strings.HasPrefix(sent.ID, "web_search_tooluse_") || !strings.Contains(string(payload), sent.ID) {
		t.Fatalf("mcp request: %+v", sent)
	}
	if h := *header; h.Get("Authorization") != "Bearer ksk_test" || h.Get("Tokentype") != "API_KEY" ||
		h.Get("X-Amz-Target") != "" || h.Get("Content-Type") != "application/x-amz-json-1.0" {
		t.Fatalf("headers: %v", h)
	}
	raw, _ := io.ReadAll(resp.Body)
	msg := gjson.ParseBytes(raw)
	toolID := msg.Get("content.0.id").String()
	if msg.Get("model").String() != "claude-sonnet-4-5" || msg.Get("content.0.type").String() != "server_tool_use" ||
		msg.Get("content.0.input.query").String() != "go release" || !strings.HasPrefix(toolID, "srvtoolu_01") ||
		msg.Get("content.1.type").String() != "web_search_tool_result" || msg.Get("content.1.tool_use_id").String() != toolID ||
		msg.Get("content.2.type").String() != "text" || msg.Get("stop_reason").String() != "end_turn" {
		t.Fatalf("message: %s", raw)
	}
	// 不在允许网站里的结果去掉；发布时间写成 page_age，摘要放在 encrypted_content。
	results := msg.Get("content.1.content").Array()
	if len(results) != 1 || results[0].Get("url").String() != "https://go.dev/doc/go1.27" ||
		results[0].Get("page_age").String() != "January 1, 2026" || results[0].Get("encrypted_content").String() != "Release\nnotes." {
		t.Fatalf("results: %s", msg.Get("content.1"))
	}
	text := msg.Get("content.2.text").String()
	if !strings.Contains(text, `Web search results for "go release"`) || !strings.Contains(text, "1. Go 1.27\n   https://go.dev/doc/go1.27\n   Published: 2026-01-01\n   Release notes.") ||
		strings.Contains(text, "other.org") {
		t.Fatalf("summary: %q", text)
	}
	if msg.Get("usage.server_tool_use.web_search_requests").Int() != 1 || msg.Get("usage.input_tokens").Int() != int64(req.InputEstimate) ||
		resp.Usage == nil || resp.Usage.WebSearches != 1 || resp.Usage.Credits != 0 || resp.SearchResults != 1 || resp.Header.Get("X-Amzn-Requestid") != "rid-1" {
		t.Fatalf("usage: %s %+v", msg.Get("usage"), resp.Usage)
	}

	// 流式：server_tool_use 的参数用 input_json_delta 给，结果整块给，正文一次给完。
	resp, _, err = c.WebSearch(context.Background(), "", cred, req, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	var names []string
	for _, e := range sse(t, string(raw)) {
		names = append(names, e[0])
		d := gjson.Parse(e[1])
		switch {
		case e[0] == "content_block_start" && d.Get("index").Int() == 0:
			if d.Get("content_block.type").String() != "server_tool_use" || d.Get("content_block.input").Raw != "{}" {
				t.Fatalf("tool start: %s", e[1])
			}
		case e[0] == "content_block_delta" && d.Get("index").Int() == 0:
			if d.Get("delta.type").String() != "input_json_delta" || d.Get("delta.partial_json").String() != `{"query":"go release"}` {
				t.Fatalf("tool delta: %s", e[1])
			}
		case e[0] == "message_delta":
			if d.Get("usage.server_tool_use.web_search_requests").Int() != 1 || d.Get("delta.stop_reason").String() != "end_turn" {
				t.Fatalf("message_delta: %s", e[1])
			}
		}
	}
	want := "message_start content_block_start content_block_delta content_block_stop content_block_start content_block_stop " +
		"content_block_start content_block_delta content_block_stop message_delta message_stop"
	if strings.Join(names, " ") != want {
		t.Fatalf("events: %v", names)
	}
}

// 上游非 2xx 原样交给调用方分类；JSON-RPC 错误按 502；没有结果照常回复。
func TestClientWebSearchErrors(t *testing.T) {
	req, _ := BuildRequest(searchRequest(t, `{"model":"claude-sonnet-4-5","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"q"}]}`))
	cred := Credential{APIKey: "ksk_test"}

	c, _, _ := mcpUpstream(t, http.StatusTooManyRequests, `{"message":"Too many requests","reason":"USER_REQUEST_RATE_EXCEEDED"}`)
	resp, _, err := c.WebSearch(context.Background(), "", cred, req, false)
	if err != nil || resp.Status != http.StatusTooManyRequests {
		t.Fatalf("429: %v %+v", err, resp)
	}
	raw, _ := io.ReadAll(resp.Body)
	if e := ClassifyError(resp.Status, resp.Header, raw, time.Now()); e.Kind != KindRateLimit {
		t.Fatalf("429 kind: %v", e.Kind)
	}

	c, _, _ = mcpUpstream(t, http.StatusOK, `{"error":{"code":-32000,"message":"internal"}}`)
	resp, _, _ = c.WebSearch(context.Background(), "", cred, req, false)
	raw, _ = io.ReadAll(resp.Body)
	if resp.Status != http.StatusBadGateway || !strings.Contains(string(raw), "web search error -32000: internal") {
		t.Fatalf("rpc error: %d %s", resp.Status, raw)
	}

	c, _, _ = mcpUpstream(t, http.StatusOK, `{"error":{"code":-32602,"message":"Tool returned no results"}}`)
	resp, _, _ = c.WebSearch(context.Background(), "", cred, req, false)
	raw, _ = io.ReadAll(resp.Body)
	if resp.Status != http.StatusOK || gjson.GetBytes(raw, "content.2.text").String() != `No web search results for "q".` ||
		len(gjson.GetBytes(raw, "content.1.content").Array()) != 0 {
		t.Fatalf("no results: %d %s", resp.Status, raw)
	}
}
