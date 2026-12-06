package relay

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

func withRequestID(id string) context.Context {
	return logx.WithRequestID(context.Background(), id)
}

// stickyEnv 是开了会话粘性的测试环境。
func stickyEnv(t *testing.T, accounts ...string) *env {
	t.Helper()
	e := newEnv(t, accounts...)
	p := e.relay.Policy()
	p.Sticky, p.StickyTTL = StickyPreferred, time.Hour
	e.relay.SetPolicy(p)
	return e
}

// turn 构造一个对话的第 n 轮请求（模型 m1）：首条用户消息相同，历史随轮次增长。
func turn(first string, n int) *kiro.MessagesRequest {
	text := func(s string) kiro.Content { return kiro.Content{{Type: "text", Text: s}} }
	msgs := []kiro.Message{{Role: "user", Content: text(first)}}
	for i := 1; i < n; i++ {
		msgs = append(msgs, kiro.Message{Role: "assistant", Content: text(fmt.Sprintf("reply %d", i))},
			kiro.Message{Role: "user", Content: text(fmt.Sprintf("more %d", i))})
	}
	return &kiro.MessagesRequest{Model: "m1", MaxTokens: 100, Messages: msgs}
}

// generateBody 发一次请求并读完，返回状态码、响应体和服务账号的 Key。
func (e *env) generateBody(model string, stream bool, msgs *kiro.MessagesRequest) (int, string, string, error) {
	e.t.Helper()
	msgs.Model = model
	return e.generateReq(context.Background(), Request{Messages: msgs, Stream: stream})
}

// keyOf 按执行层的做法转换请求后取会话粘性键。
func keyOf(t *testing.T, req Request) string {
	t.Helper()
	if req.Messages != nil && len(req.Messages.Messages) > 0 {
		built, err := kiro.BuildRequest(req.Messages)
		if err != nil {
			t.Fatal(err)
		}
		req.built = built
	}
	key, _ := affinityKey(req)
	return key
}

// 同一对话的多轮粘在同一个账号上；不同对话照常轮询分散。
func TestStickyConversation(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	served := map[string]bool{}
	for c := range 4 {
		var first string
		for n := 1; n <= 3; n++ {
			status, _, rt, err := e.generateBody("m1", false, turn(fmt.Sprintf("conversation %d", c), n))
			if err != nil || status != http.StatusOK {
				t.Fatalf("conversation %d turn %d: %d %v", c, n, status, err)
			}
			if n == 1 {
				first = rt
			} else if rt != first {
				t.Fatalf("conversation %d turn %d moved from %s to %s", c, n, first, rt)
			}
		}
		served[first] = true
	}
	if len(served) != 2 {
		t.Fatalf("different conversations should spread over accounts: %v", served)
	}
}

// 绑定的账号这次失败（5xx，不休息）时换号重试，只是临时借号：绑定不变，下一轮回到原账号。
func TestStickyDivertKeepsBinding(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	p := e.relay.Policy()
	p.ServerErrorCooldown = 0
	e.relay.SetPolicy(p)
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	_, _, owner, err := e.generateBody("m1", false, turn("hello", 1))
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"a": "b", "b": "a"}[owner]
	e.up.Script(owner, http.StatusServiceUnavailable)
	_, _, rt, err := e.generateBody("m1", false, turn("hello", 2))
	if err != nil || rt != other {
		t.Fatalf("after failure should borrow %s, got %s %v", other, rt, err)
	}
	if _, _, rt, _ := e.generateBody("m1", false, turn("hello", 3)); rt != owner {
		t.Fatalf("should go back to the bound account %s, got %s", owner, rt)
	}
}

// 绑定的账号恢复不了（长冷却）时改绑：之后一直用新账号，原账号恢复了也不回去。
func TestStickySwitchRebinds(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	_, _, owner, err := e.generateBody("m1", false, turn("hello", 1))
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"a": "b", "b": "a"}[owner]
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Hour), "quota_exhausted", "m1")
	if _, _, rt, err := e.generateBody("m1", false, turn("hello", 2)); err != nil || rt != other {
		t.Fatalf("should switch to %s, got %s %v", other, rt, err)
	}
	key := keyOf(t, Request{Messages: turn("hello", 1)})
	if got := e.relay.affinity.get(key, time.Now(), time.Hour); got != e.ids[other] {
		t.Fatalf("binding should move to %s, got %d", other, got)
	}
}

// 用量详情：新对话、沿用绑定的账号、临时借号（原账号短冷却）、改绑（原账号长冷却）。
func TestStickyUsageDetail(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	gen := func(id string, n int) {
		t.Helper()
		resp, err := e.relay.Generate(withRequestID(id), Request{Messages: turn("detail", n)})
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
	gen("r-new", 1)
	gen("r-hit", 2)
	owner := ""
	key := keyOf(t, Request{Messages: turn("detail", 1)})
	for rt, id := range e.ids {
		if e.relay.affinity.get(key, time.Now(), time.Hour) == id {
			owner = rt
		}
	}
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Minute), "rate_limit", "m1")
	gen("r-divert", 3)
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Hour), "quota_exhausted", "m1")
	gen("r-switch", 4)

	if _, d := e.usageByRequest("r-new"); d.Affinity == nil || d.Affinity.Result != AffinityNew || d.Affinity.Source != store.SessionFirstMessage {
		t.Fatalf("new: %+v", d.Affinity)
	}
	if _, d := e.usageByRequest("r-hit"); d.Affinity == nil || d.Affinity.Result != AffinityHit {
		t.Fatalf("hit: %+v", d.Affinity)
	}
	for id, want := range map[string]string{"r-divert": AffinityDiverted, "r-switch": AffinitySwitched} {
		_, d := e.usageByRequest(id)
		if d.Affinity == nil || d.Affinity.Result != want || d.Affinity.Reason != pool.AffinityCooldown ||
			d.Affinity.FromAccountID != e.ids[owner] || d.Affinity.FromAccount == "" {
			t.Fatalf("%s: %+v", id, d.Affinity)
		}
	}
}

// 记录闲置超过失效时间就不再粘；满了先清过期的，再清最久没用的。
func TestAffinityStore(t *testing.T) {
	s := newAffinityStore(10)
	now := time.Now()
	s.set("k", 7, now, time.Hour)
	if got := s.get("k", now.Add(30*time.Minute), time.Hour); got != 7 {
		t.Fatalf("within ttl: %d", got)
	}
	if got := s.get("k", now.Add(2*time.Hour), time.Hour); got != 0 {
		t.Fatalf("expired: %d", got)
	}
	for i := range 10 {
		s.set(fmt.Sprintf("k%d", i), int64(i), now.Add(time.Duration(i)*time.Second), time.Hour)
	}
	s.set("new", 99, now.Add(time.Minute), time.Hour)
	if len(s.entries) > 10 || s.get("k0", now.Add(time.Minute), time.Hour) != 0 || s.get("new", now.Add(time.Minute), time.Hour) != 99 {
		t.Fatalf("eviction: %d entries", len(s.entries))
	}
	if key, _ := affinityKey(Request{Messages: &kiro.MessagesRequest{Model: "m1"}}); key != "" {
		t.Fatal("request without user message should not be sticky")
	}
}

// 客户端给了会话标识时按它认对话：首条消息相同、标识不同的是两个对话（分到不同账号），标识相同、首条消息不同的是
// 同一个对话（沿用账号）；用量详情记下依据。没有用户消息但有标识时也粘。
func TestStickyExplicitSession(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	gen := func(id, session, first string) {
		t.Helper()
		resp, err := e.relay.Generate(withRequestID(id), Request{Messages: turn(first, 1),
			Session: session, SessionSource: store.SessionHeader})
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
	gen("s1", "user-1", "hi")
	gen("s2", "user-2", "hi")
	gen("s3", "user-1", "a different first message")
	for id, want := range map[string]string{"s1": AffinityNew, "s2": AffinityNew, "s3": AffinityHit} {
		if _, d := e.usageByRequest(id); d.Affinity == nil || d.Affinity.Result != want || d.Affinity.Source != store.SessionHeader {
			t.Fatalf("%s: affinity = %+v, want %s", id, d.Affinity, want)
		}
	}
	k1 := keyOf(t, Request{Messages: turn("hi", 1), Session: "user-1", SessionSource: store.SessionHeader})
	k2 := keyOf(t, Request{Messages: turn("hi", 1), Session: "user-2", SessionSource: store.SessionHeader})
	if e.relay.affinity.get(k1, time.Now(), time.Hour) == e.relay.affinity.get(k2, time.Now(), time.Hour) {
		t.Fatal("two conversations on two accounts should be remembered separately")
	}
	if key, source := affinityKey(Request{Messages: &kiro.MessagesRequest{Model: "m1"}, Session: "x", SessionSource: store.SessionHeader}); key == "" || source != store.SessionHeader {
		t.Fatal("a session without user message should still be sticky")
	}
}
