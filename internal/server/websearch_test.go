package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/store"
)

// 端到端：Claude Code 的搜索请求不调用模型，直接搜（允许的网站拼成 site:），回 server_tool_use、搜索结果和正文；
// 用量不记 credit，费用按 token 价加上每次的搜索费，详情里有搜索词、次数和结果条数。
func TestWebSearchEndToEnd(t *testing.T) {
	mock := mockupstream.New()
	svc, st := newTestServiceWith(t, mock)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	importTestAccount(t, srv, "ksk_search")
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/claude-sonnet-4.5", nil, `{"input":1,"output":2}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("price: %d %s", resp.StatusCode, readBody(resp))
	}
	secret := createTestKey(t, srv, `{"name":"search"}`)
	auth := map[string]string{"x-api-key": secret}
	body := `{"model":"claude-sonnet-4-5","max_tokens":1000,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":8,
		"allowed_domains":["example.com"]}],"messages":[{"role":"user","content":"Perform a web search for the query: golang"}]}`

	resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body)
	raw := readBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search: %d %s", resp.StatusCode, raw)
	}
	msg := gjson.Parse(raw)
	if msg.Get("content.#.type").String() != `["server_tool_use","web_search_tool_result","text"]` ||
		msg.Get("content.1.content.#.url").String() != `["https://example.com/a"]` ||
		msg.Get("usage.server_tool_use.web_search_requests").Int() != 1 || msg.Get("model").String() != "claude-sonnet-4-5" {
		t.Fatalf("message: %s", raw)
	}

	resp = doReq(t, srv, http.MethodPost, "/v1/messages", auth, strings.Replace(body, `"max_tokens":1000`, `"max_tokens":1000,"stream":true`, 1))
	stream := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(stream, `"type":"server_tool_use"`) || !strings.Contains(stream, "event: message_stop") {
		t.Fatalf("stream: %d %s", resp.StatusCode, stream)
	}

	// 带别的工具的请求照常调用模型，web_search 去掉。
	mixed := strings.Replace(body, `"allowed_domains":["example.com"]}]`, `"allowed_domains":["example.com"]},{"name":"Read","input_schema":{"type":"object"}}]`, 1)
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, mixed); resp.StatusCode != http.StatusOK || !strings.Contains(readBody(resp), "Hello from") {
		t.Fatalf("mixed tools should go to the model")
	}

	if got := mock.Searches("ksk_search"); len(got) != 2 || got[0] != "golang site:example.com" {
		t.Fatalf("searches: %v", got)
	}
	if gen, _ := mock.Calls("ksk_search"); gen != 1 {
		t.Fatalf("generate calls: %d", gen)
	}

	if err := svc.relay.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var records []*store.UsageRecord
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if records, _ = st.RecentUsage(ctx, 10); len(records) >= 3 {
			break
		}
	}
	searches := 0
	for _, r := range records {
		d := gjson.ParseBytes(r.Detail)
		// 搜索和调用模型的请求都完整返回了，记下回给客户端的结束原因（模拟上游不给原始值）。
		if d.Get("stop_reason").String() != "end_turn" || d.Get("upstream_stop_reason").Exists() {
			t.Fatalf("stop reason: %s", r.Detail)
		}
		if !d.Get("web_search").Exists() {
			continue
		}
		searches++
		tokenNanos := r.PromptTokens*1000 + r.OutputTokens*2000 // 单价 1、2 美元每百万 token
		if r.StatusCode != http.StatusOK || r.Credits != nil || r.CostNanos == nil || *r.CostNanos != tokenNanos+pricing.WebSearchPrice ||
			d.Get("web_search.query").String() != "golang" || d.Get("web_search.requests").Int() != 1 || d.Get("web_search.results").Int() != 1 ||
			d.Get("cost.web_searches").Int() != 1 || d.Get("cost.web_search").Int() != pricing.WebSearchPrice || d.Get("response_id").String() != "search-ksk_search" {
			t.Fatalf("usage record: %+v %s", r, r.Detail)
		}
	}
	if searches != 2 {
		t.Fatalf("search records: %d of %d", searches, len(records))
	}
}

// 搜索失败按现有规则处理：Key 失效的账号停用、换号重试；都失效时没号可用。
func TestWebSearchSwitchesAccount(t *testing.T) {
	mock := mockupstream.New()
	svc, _ := newTestServiceWith(t, mock)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	a, b := importTestAccount(t, srv, "ksk_a"), importTestAccount(t, srv, "ksk_b")
	mock.Script("ksk_a", mockupstream.InvalidKey)
	mock.Script("ksk_b", mockupstream.InvalidKey)
	secret := createTestKey(t, srv, `{"name":"search"}`)
	body := `{"model":"claude-sonnet-4-5","max_tokens":100,"tools":[{"type":"web_search_20250305","name":"web_search"}],
		"messages":[{"role":"user","content":"Perform a web search for the query: q"}]}`
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", map[string]string{"x-api-key": secret}, body)
	raw := readBody(resp)
	if resp.StatusCode != http.StatusServiceUnavailable || len(mock.Searches("ksk_a")) != 1 || len(mock.Searches("ksk_b")) != 1 {
		t.Fatalf("status %d %s, searches a=%v b=%v", resp.StatusCode, raw, mock.Searches("ksk_a"), mock.Searches("ksk_b"))
	}
	accounts := gjson.Parse(readBody(doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, "")))
	for _, id := range []int64{a, b} {
		if s := accounts.Get(fmt.Sprintf("accounts.#(id==%d).status", id)).String(); s != store.StatusDisabled {
			t.Fatalf("account %d should be disabled: %q", id, s)
		}
	}
}
