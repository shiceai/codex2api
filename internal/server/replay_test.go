package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// replayUpstream 是带推理的假上游：第 n 次生成请求回一条推理（加密内容 gAAAAA-n）和一条正文"Reply n."，请求带了
// tools 时正文换成一次工具调用 call_n；记下每次的请求体。其余请求交给模拟上游。
type replayUpstream struct {
	mock   *mockupstream.Server
	mu     sync.Mutex
	bodies [][]byte
}

func (u *replayUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isGenerate(r) {
		u.mock.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.bodies = append(u.bodies, body)
	n := len(u.bodies)
	u.mu.Unlock()
	reasoning := fmt.Sprintf(`{"id":"rs_%d","type":"reasoning","summary":[{"type":"summary_text","text":"think %d"}],"encrypted_content":"gAAAAA-%d"}`, n, n, n)
	reply := fmt.Sprintf(`{"id":"msg_%d","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Reply %d.","annotations":[]}]}`, n, n)
	if gjson.GetBytes(body, "tools").Exists() {
		reply = fmt.Sprintf(`{"id":"fc_%d","type":"function_call","status":"completed","call_id":"call_%d","name":"lookup","arguments":"{\"q\":\"x\",\"n\":%d}"}`, n, n, n)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(data, "type").String(), data)
	}
	resp := func(status, output string) string {
		return fmt.Sprintf(`{"id":"resp_%d","object":"response","status":%q,"output":[%s],"usage":{"input_tokens":30,"output_tokens":7,"output_tokens_details":{"reasoning_tokens":3}}}`, n, status, output)
	}
	send(`{"type":"response.created","response":` + resp("in_progress", "") + `}`)
	send(`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`)
	if !gjson.GetBytes(body, "tools").Exists() {
		send(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_%d","output_index":1,"content_index":0,"delta":"Reply %d."}`, n, n))
	}
	send(`{"type":"response.output_item.done","output_index":1,"item":` + reply + `}`)
	send(`{"type":"response.completed","response":` + resp("completed", reasoning+","+reply) + `}`)
}

// input 返回第 i 次（从 1 起）生成请求的 input 里各条目的 type:id（没有 id 的写 role 或 call_id）。
func (u *replayUpstream) input(t *testing.T, i int) string {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.bodies) < i {
		t.Fatalf("only %d generate requests", len(u.bodies))
	}
	var parts []string
	for _, it := range gjson.GetBytes(u.bodies[i-1], "input").Array() {
		id := it.Get("id").String()
		if id == "" {
			id = it.Get("role").String() + it.Get("call_id").String()
		}
		parts = append(parts, it.Get("type").String()+":"+id)
	}
	return strings.Join(parts, " ")
}

// replayedOf 返回用量记录（按请求顺序）详情里换回的回复条数。
func replayedOf(t *testing.T, st *store.Store, n int) []int {
	t.Helper()
	logs := waitUsage(t, st, n)
	out := make([]int, n)
	for i, l := range logs[:n] {
		var d store.UsageDetail
		_ = json.Unmarshal(l.Detail, &d)
		out[n-1-i] = d.Replayed
	}
	return out
}

// Chat 多轮：每轮的回复（非流式、流式）记下来，下一轮客户端带回时换回上游的原始输出（推理和条目 ID）；用量详情记换了
// 几条。别的 Key 发同样的对话不换。
func TestChatReplaysReasoning(t *testing.T) {
	up := &replayUpstream{mock: mockupstream.NewServer()}
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	msgs := `{"role":"system","content":"be brief"},{"role":"user","content":"hi"}`
	chat := func(stream bool, msgs string, h map[string]string) string {
		t.Helper()
		resp := doReq(t, srv, http.MethodPost, "/v1/chat/completions", h,
			fmt.Sprintf(`{"model":"mock-standard","stream":%v,"messages":[%s]}`, stream, msgs))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, readBody(resp))
		}
		return readBody(resp)
	}
	if out := chat(false, msgs, h); !strings.Contains(out, "Reply 1.") {
		t.Fatalf("turn 1: %s", out)
	}
	msgs += `,{"role":"assistant","content":"Reply 1. "},{"role":"user","content":"more"}`
	if out := chat(true, msgs, h); !strings.Contains(out, "Reply 2.") {
		t.Fatalf("turn 2: %s", out)
	}
	msgs += `,{"role":"assistant","content":"Reply 2."},{"role":"user","content":"end"}`
	chat(false, msgs, h)

	if got, want := up.input(t, 2), "message:developer message:user reasoning:rs_1 message:msg_1 message:user"; got != want {
		t.Fatalf("turn 2 input:\n got %s\nwant %s", got, want)
	}
	want3 := "message:developer message:user reasoning:rs_1 message:msg_1 message:user reasoning:rs_2 message:msg_2 message:user"
	if got := up.input(t, 3); got != want3 {
		t.Fatalf("turn 3 input:\n got %s\nwant %s", got, want3)
	}
	if !strings.Contains(string(up.bodies[2]), `"encrypted_content":"gAAAAA-2"`) ||
		gjson.GetBytes(up.bodies[0], "include").Raw != `["reasoning.encrypted_content"]` {
		t.Fatalf("turn 3 body: %s", up.bodies[2])
	}
	if got := replayedOf(t, st, 3); fmt.Sprint(got) != "[0 1 2]" {
		t.Fatalf("replayed = %v", got)
	}

	other := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"other"}`)}
	chat(false, msgs, other)
	if got := up.input(t, 4); strings.Contains(got, "rs_") {
		t.Fatalf("another key should not replay: %s", got)
	}
}

// Anthropic 工具调用：回复里的调用记下来，下一轮带回 tool_use（参数重新序列化过）和 tool_result 时换回原始输出。
func TestMessagesReplaysReasoning(t *testing.T) {
	up := &replayUpstream{mock: mockupstream.NewServer()}
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)

	tools := `"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", h,
		`{"model":"mock-standard","max_tokens":100,`+tools+`,"messages":[{"role":"user","content":"find x"}]}`)
	out := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(out, `"id":"call_1"`) {
		t.Fatalf("turn 1: %d %s", resp.StatusCode, out)
	}
	resp = doReq(t, srv, http.MethodPost, "/v1/messages", h, `{"model":"mock-standard","max_tokens":100,`+tools+`,"messages":[
		{"role":"user","content":"find x"},
		{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{"n": 1, "q": "x"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"found"}]}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("turn 2: %d %s", resp.StatusCode, readBody(resp))
	}
	readBody(resp)
	if got, want := up.input(t, 2), "message:user reasoning:rs_1 function_call:fc_1 function_call_output:call_1"; got != want {
		t.Fatalf("turn 2 input:\n got %s\nwant %s", got, want)
	}
	if got := replayedOf(t, st, 2); fmt.Sprint(got) != "[0 1]" {
		t.Fatalf("replayed = %v", got)
	}
}

// 记录过期（闲置超过 replayTTL）后不再换；用过的记录重新计时。超过总量上限时先丢最久没用的。
func TestReplayCacheExpiry(t *testing.T) {
	c := newReplayCache()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	items := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]}`)}
	key, _, _ := convert.ReplayEntry(convert.Digest{}, items)
	c.remember(1, convert.Digest{}, items)
	now = now.Add(replayTTL - time.Minute)
	if c.get(1, key) == nil || c.get(2, key) != nil {
		t.Fatal("should hit within the TTL for the same key only")
	}
	now = now.Add(replayTTL - time.Minute)
	if c.get(1, key) == nil {
		t.Fatal("a used entry restarts its TTL")
	}
	now = now.Add(replayTTL + time.Second)
	if c.get(1, key) != nil || c.size != 0 || c.order.Len() != 0 {
		t.Fatalf("should expire: size %d entries %d", c.size, c.order.Len())
	}

	big := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` +
		strings.Repeat("x", replayLimit/10) + `"}]}`)}
	for i := range 12 {
		c.remember(1, convert.Digest{byte(i)}, big)
	}
	if c.size > replayLimit || c.order.Len() >= 12 {
		t.Fatalf("over the limit: size %d entries %d", c.size, c.order.Len())
	}
	first, _, _ := convert.ReplayEntry(convert.Digest{0}, big)
	last, _, _ := convert.ReplayEntry(convert.Digest{11}, big)
	if c.get(1, first) != nil || c.get(1, last) == nil {
		t.Fatal("should drop the least recently used first")
	}
}
