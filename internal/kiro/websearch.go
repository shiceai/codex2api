package kiro

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// 联网搜索（未实抓核对）：Claude Code 的 WebSearch 工具发的是单独的搜索请求（工具只有 web_search，最后一条用户消息是
// "Perform a web search for the query: …"），官方由服务端执行搜索、模型再整理。Kiro 数据面有搜索接口（/mcp，JSON-RPC
// tools/call web_search），这类请求不经过模型：直接搜，结果按 Messages 的服务端工具格式回给客户端：server_tool_use、
// web_search_tool_result 和一段列出结果的正文（网关不替模型写评论）。搜索本身不扣 credit（2026-12-04 实测）。
// 带别的工具的请求里的 web_search 照旧去掉（见 convertTools）。

// webSearchPrefix 是 Claude Code 搜索请求里用户消息的前缀，后面是搜索词。
const webSearchPrefix = "Perform a web search for the query: "

const (
	mcpResponseLimit = 4 << 20
	// snippetMax 是正文里每条结果摘要的最大字数。
	snippetMax = 500
)

// WebSearch 是一次单独的联网搜索请求（见 Request.WebSearch）。
type WebSearch struct {
	// Query 是搜索词：最后一条用户消息的文字，去掉 Claude Code 的前缀。
	Query string
	// Allowed、Blocked 是工具的 allowed_domains、blocked_domains：拼进发给上游的搜索词（site:），结果再按它们过滤一遍。
	Allowed, Blocked []string
}

// isWebSearchTool 报告工具是不是 Messages 的联网搜索工具（web_search_20250305、web_search_20260209 等）。
func isWebSearchTool(t Tool) bool {
	return strings.HasPrefix(t.Type, "web_search_")
}

// detectWebSearch 识别单独的联网搜索请求：工具都是联网搜索、tool_choice 没禁止它、最后一条用户消息有文字。不是时返回 nil。
func detectWebSearch(req *MessagesRequest) *WebSearch {
	var tool *Tool
	for i := range req.Tools {
		if !isWebSearchTool(req.Tools[i]) {
			return nil
		}
		if tool == nil {
			tool = &req.Tools[i]
		}
	}
	if tool == nil || !allowsTool(req.ToolChoice, tool.Name) {
		return nil
	}
	query := strings.TrimSpace(strings.TrimPrefix(lastUserText(req.Messages), webSearchPrefix))
	if query == "" {
		return nil
	}
	return &WebSearch{Query: query, Allowed: cleanDomains(tool.AllowedDomains), Blocked: cleanDomains(tool.BlockedDomains)}
}

// allowsTool 报告 tool_choice 是否允许调用这个工具：没给、auto、any，或 tool 指名它。
func allowsTool(raw json.RawMessage, name string) bool {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &tc) != nil {
		return false
	}
	switch tc.Type {
	case "auto", "any":
		return true
	case "tool":
		return tc.Name != "" && (tc.Name == name || tc.Name == "web_search")
	}
	return false
}

// lastUserText 返回最后一条用户消息里的文字（多个文本块用换行连接）。
func lastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		var texts []string
		for _, b := range msgs[i].Content {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

// cleanDomains 规范化域名列表：小写，去掉协议和末尾的斜杠，空的不要。
func cleanDomains(in []string) []string {
	var out []string
	for _, d := range in {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		if d = strings.TrimRight(d, "/"); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// upstreamQuery 是发给上游的搜索词：允许的网站拼成 site:（多个用 OR），屏蔽的拼成 -site:。
func (ws *WebSearch) upstreamQuery() string {
	q := ws.Query
	var sites []string
	for _, d := range ws.Allowed {
		sites = append(sites, "site:"+d)
	}
	if len(sites) > 0 {
		q += " " + strings.Join(sites, " OR ")
	}
	for _, d := range ws.Blocked {
		q += " -site:" + d
	}
	return q
}

// keeps 报告结果的网址符不符合允许、屏蔽的网站：网站写的是域名时含子域名，带路径时还要路径前缀相同。
func (ws *WebSearch) keeps(rawURL string) bool {
	if len(ws.Allowed) == 0 && len(ws.Blocked) == 0 {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return len(ws.Allowed) == 0
	}
	host, path := strings.ToLower(u.Hostname()), strings.ToLower(u.EscapedPath())
	match := func(d string) bool {
		dh, dp, _ := strings.Cut(d, "/")
		if host != dh && !strings.HasSuffix(host, "."+dh) {
			return false
		}
		return dp == "" || strings.HasPrefix(strings.TrimPrefix(path, "/"), dp)
	}
	for _, d := range ws.Blocked {
		if match(d) {
			return false
		}
	}
	if len(ws.Allowed) == 0 {
		return true
	}
	for _, d := range ws.Allowed {
		if match(d) {
			return true
		}
	}
	return false
}

// searchResult 是上游的一条搜索结果（另有 id、maxVerbatimWordLimit、publicDomain，用不上）。
type searchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	// PublishedDate 是发布时间（Unix 毫秒），没有时为 null。
	PublishedDate *int64 `json:"publishedDate"`
}

// mcpRequest 是 /mcp 的请求体：JSON-RPC 2.0 的 tools/call。
type mcpRequest struct {
	ID      string `json:"id"`
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  struct {
		Name      string `json:"name"`
		Arguments struct {
			Query string `json:"query"`
		} `json:"arguments"`
	} `json:"params"`
}

// newMCPRequest 构造搜索请求。id 形如 web_search_tooluse_{22 位字母数字}_{Unix 毫秒}_{8 位小写字母数字}（未实抓核对）。
func newMCPRequest(query string, now time.Time) mcpRequest {
	r := mcpRequest{
		ID:      fmt.Sprintf("web_search_tooluse_%s_%d_%s", randomFrom(alnum, 22), now.UnixMilli(), randomFrom(lowerAlnum, 8)),
		JSONRPC: "2.0",
		Method:  "tools/call",
	}
	r.Params.Name = "web_search"
	r.Params.Arguments.Query = query
	return r
}

const (
	alnum      = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	lowerAlnum = "abcdefghijklmnopqrstuvwxyz0123456789"
)

func randomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand 不会失败
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// mcpResponse 是 /mcp 的响应：成功时 result.content[0].text 是搜索结果的 JSON 字符串；失败时是 error，或 result.isError。
type mcpResponse struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result *struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
}

// mcpNoResults 是搜不到结果时上游的 JSON-RPC 错误（未实抓核对），当成没有结果。
const mcpNoResults = -32602

// parseSearchResults 解析 /mcp 的响应，返回搜索结果；上游报错或格式不对时返回错误说明。
func parseSearchResults(raw []byte) ([]searchResult, error) {
	var resp mcpResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("invalid web search response: %w", err)
	}
	if e := resp.Error; e != nil {
		if e.Code == mcpNoResults && strings.Contains(strings.ToLower(e.Message), "no results") {
			return nil, nil
		}
		return nil, fmt.Errorf("web search error %d: %s", e.Code, e.Message)
	}
	if resp.Result == nil {
		return nil, fmt.Errorf("invalid web search response: no result")
	}
	var text string
	for _, c := range resp.Result.Content {
		if c.Type == "text" {
			text = c.Text
			break
		}
	}
	if resp.Result.IsError {
		return nil, fmt.Errorf("web search error: %s", truncateRunes(text, messageLimit))
	}
	var out struct {
		Results []searchResult `json:"results"`
		Error   string         `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("invalid web search results: %w", err)
	}
	if out.Error != "" && len(out.Results) == 0 {
		return nil, fmt.Errorf("web search error: %s", out.Error)
	}
	return out.Results, nil
}

// setMCPHeaders 设置 /mcp 的请求头：和数据面相同的 CLI 风格，不带 x-amz-target 和 optout（未实抓核对）。
func (c *Client) setMCPHeaders(h http.Header, cred Credential) {
	c.setDataHeaders(h, cred)
	h.Del("X-Amz-Target")
	h.Del("X-Amzn-Codewhisperer-Optout")
}

// WebSearch 调上游的联网搜索，按 stream 把结果转成流式或非流式的 Messages 响应（见 renderWebSearch）。req 是 BuildRequest
// 转好的请求，req.WebSearch 非空；proxy 是账号绑定的代理（空为直连）。返回发出的请求体（失败时保存正文用）。
// 和 Generate 一样：上游非 2xx 时 Body 是原始错误，交给调用方分类；上游返回了搜索错误时按 502 返回；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError。
func (c *Client) WebSearch(ctx context.Context, proxy string, cred Credential, req *Request, stream bool) (*Response, []byte, error) {
	ws := req.WebSearch
	if ws == nil {
		return nil, nil, fmt.Errorf("not a web search request")
	}
	rt, err := c.route(proxy)
	if err != nil {
		return nil, nil, err
	}
	payload, err := json.Marshal(newMCPRequest(ws.upstreamQuery(), time.Now()))
	if err != nil {
		return nil, nil, err
	}
	resp, err := sendData(ctx, rt.data, c.runtimeURL(cred.region())+"/mcp", payload, func(h http.Header) { c.setMCPHeaders(h, cred) })
	if err != nil {
		return nil, payload, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, mcpResponseLimit))
	if err != nil {
		return nil, payload, err
	}
	out := &Response{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header.Clone(), HeaderAt: time.Now(),
		Body: io.NopCloser(bytes.NewReader(raw))}
	if resp.StatusCode/100 != 2 {
		return out, payload, nil
	}
	results, err := parseSearchResults(raw)
	if err != nil {
		msg, _ := json.Marshal(map[string]string{"message": err.Error()})
		out.Status = http.StatusBadGateway
		out.Body = io.NopCloser(bytes.NewReader(msg))
		return out, payload, nil
	}
	kept := results[:0]
	for _, r := range results {
		if ws.keeps(r.URL) {
			kept = append(kept, r)
		}
	}
	body, usage := renderWebSearch(req, kept, stream)
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.Usage = &usage
	out.SearchResults = len(kept)
	if stream {
		out.Header.Set("Content-Type", "text/event-stream")
	} else {
		out.Header.Set("Content-Type", "application/json")
	}
	return out, payload, nil
}

// renderWebSearch 把搜索结果写成 Messages 响应：server_tool_use（搜索词）、web_search_tool_result（标题、网址、
// 发布时间，摘要放在 encrypted_content 里）、列出结果的正文。用量：输入是本地估算的请求，输出按正文估算，
// server_tool_use.web_search_requests 为 1。
func renderWebSearch(req *Request, results []searchResult, stream bool) ([]byte, Usage) {
	ws := req.WebSearch
	toolID := "srvtoolu_01" + randomBase58(22)
	items := make([]any, 0, len(results))
	for _, r := range results {
		var age any
		if r.PublishedDate != nil && *r.PublishedDate > 0 {
			age = time.UnixMilli(*r.PublishedDate).UTC().Format("January 2, 2006")
		}
		items = append(items, map[string]any{"type": "web_search_result", "title": r.Title, "url": r.URL,
			"encrypted_content": r.Snippet, "page_age": age})
	}
	input := map[string]any{"query": ws.Query}
	summary := searchSummary(ws.Query, results)
	usage := Usage{InputTokens: int64(req.InputEstimate), OutputTokens: int64(estimateTokens(summary)), Estimated: true, WebSearches: 1,
		StopReason: "end_turn"}
	msgID := NewMessageID()
	if !stream {
		raw, _ := json.Marshal(map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": req.clientModel,
			"content": []any{
				map[string]any{"type": "server_tool_use", "id": toolID, "name": "web_search", "input": input},
				map[string]any{"type": "web_search_tool_result", "tool_use_id": toolID, "content": items},
				map[string]any{"type": "text", "text": summary},
			},
			"stop_reason": "end_turn", "stop_sequence": nil, "usage": usageJSON(usage),
		})
		return raw, usage
	}
	var buf bytes.Buffer
	block := func(index int, start map[string]any, delta map[string]any) {
		sseEvent(&buf, "content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": start})
		if delta != nil {
			sseEvent(&buf, "content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
		}
		sseEvent(&buf, "content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	}
	sseEvent(&buf, "message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": msgID, "type": "message", "role": "assistant", "model": req.clientModel,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": usageJSON(Usage{InputTokens: usage.InputTokens, OutputTokens: 1}),
	}})
	// 和官方一样：server_tool_use 的参数用 input_json_delta 给出。
	inputJSON, _ := json.Marshal(input)
	block(0, map[string]any{"type": "server_tool_use", "id": toolID, "name": "web_search", "input": map[string]any{}},
		map[string]any{"type": "input_json_delta", "partial_json": string(inputJSON)})
	block(1, map[string]any{"type": "web_search_tool_result", "tool_use_id": toolID, "content": items}, nil)
	block(2, map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": summary})
	sseEvent(&buf, "message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": usageJSON(usage)})
	sseEvent(&buf, "message_stop", map[string]any{"type": "message_stop"})
	return buf.Bytes(), usage
}

// searchSummary 是回给客户端的正文：逐条列出标题、网址、发布时间和摘要。Claude Code 只把搜索结果的标题和网址交给模型，
// 摘要要写在正文里模型才看得到。
func searchSummary(query string, results []searchResult) string {
	if len(results) == 0 {
		return fmt.Sprintf("No web search results for %q.", query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Web search results for %q:\n", query)
	for i, r := range results {
		fmt.Fprintf(&b, "\n%d. %s\n   %s\n", i+1, oneLine(r.Title), r.URL)
		if r.PublishedDate != nil && *r.PublishedDate > 0 {
			fmt.Fprintf(&b, "   Published: %s\n", time.UnixMilli(*r.PublishedDate).UTC().Format("2006-01-02"))
		}
		if s := oneLine(r.Snippet); s != "" {
			if utf8.RuneCountInString(s) > snippetMax {
				s = string([]rune(s)[:snippetMax]) + "…"
			}
			fmt.Fprintf(&b, "   %s\n", s)
		}
	}
	return b.String()
}

// oneLine 把空白（含换行）压成一个空格。
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
