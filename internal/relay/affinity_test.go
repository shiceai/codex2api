package relay

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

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

// turn 构造对话 session 的一轮请求（模型 m1），会话标识来自 X-Session-Id。
func turn(session string) Request {
	return Request{Body: reqBody("m1"), Model: "m1", Session: session, SessionSource: store.SessionHeader}
}

// generateTurn 发对话 session 的一轮请求并读完，返回状态码、响应体和服务账号的令牌。
func (e *env) generateTurn(session string) (int, string, string, error) {
	e.t.Helper()
	return e.generateReq(context.Background(), turn(session))
}

// keyOf 取请求的会话粘性键。
func keyOf(req Request) string {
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
			status, _, rt, err := e.generateTurn(fmt.Sprintf("conversation %d", c))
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
	_, _, owner, err := e.generateTurn("hello")
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"a": "b", "b": "a"}[owner]
	e.up.Script(owner, http.StatusServiceUnavailable)
	_, _, rt, err := e.generateTurn("hello")
	if err != nil || rt != other {
		t.Fatalf("after failure should borrow %s, got %s %v", other, rt, err)
	}
	if _, _, rt, _ := e.generateTurn("hello"); rt != owner {
		t.Fatalf("should go back to the bound account %s, got %s", owner, rt)
	}
}

// 绑定的账号恢复不了（长冷却）时改绑：之后一直用新账号，原账号恢复了也不回去。
func TestStickySwitchRebinds(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	_, _, owner, err := e.generateTurn("hello")
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"a": "b", "b": "a"}[owner]
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Hour), "quota_exhausted", "m1")
	if _, _, rt, err := e.generateTurn("hello"); err != nil || rt != other {
		t.Fatalf("should switch to %s, got %s %v", other, rt, err)
	}
	key := keyOf(turn("hello"))
	if got := e.relay.affinity.get(key, time.Now(), time.Hour); got != e.ids[other] {
		t.Fatalf("binding should move to %s, got %d", other, got)
	}
}

// 用量详情：新对话、沿用绑定的账号、临时借号（原账号短冷却）、改绑（原账号长冷却）。
func TestStickyUsageDetail(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	gen := func(id string) {
		t.Helper()
		resp, err := e.relay.Generate(withRequestID(id), turn("detail"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
	gen("r-new")
	gen("r-hit")
	owner := ""
	key := keyOf(turn("detail"))
	for rt, id := range e.ids {
		if e.relay.affinity.get(key, time.Now(), time.Hour) == id {
			owner = rt
		}
	}
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Minute), "rate_limit", "m1")
	gen("r-divert")
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Hour), "quota_exhausted", "m1")
	gen("r-switch")

	if _, d := e.usageByRequest("r-new"); d.Affinity == nil || d.Affinity.Result != AffinityNew || d.Affinity.Source != store.SessionHeader {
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
	if key := keyOf(Request{Body: reqBody("m1"), Model: "m1"}); key != "" {
		t.Fatal("request without a session should not be sticky")
	}
}

// 粘性键按 API Key、模型、会话标识的来源和值区分：同一个标识在不同 Key、不同模型、不同来源下是不同的对话。
func TestAffinityKeyScope(t *testing.T) {
	base := turn("user-1")
	keys := map[string]bool{keyOf(base): true}
	for _, req := range []Request{
		func() Request { r := base; r.APIKeyID = 7; return r }(),
		func() Request { r := base; r.Model = "m2"; return r }(),
		func() Request { r := base; r.SessionSource = store.SessionPromptCacheKey; return r }(),
		turn("user-2"),
	} {
		k := keyOf(req)
		if k == "" || keys[k] {
			t.Fatalf("key should be distinct: %+v", req)
		}
		keys[k] = true
	}
	if keyOf(base) != keyOf(turn("user-1")) {
		t.Fatal("same session should give the same key")
	}
}

// 没有会话标识时按内容指纹粘：同一个指纹的请求粘在同一个账号上，用量详情记"按内容"；内容指纹和同值的会话标识认成不同
// 对话；按内容认的对话在严格方式下也不等绑定的账号。
func TestContentAffinity(t *testing.T) {
	e := stickyEnv(t, "a", "b")
	e.setCatalog("a", "m1")
	e.setCatalog("b", "m1")
	byContent := func(fp string) Request {
		return Request{Body: reqBody("m1"), Model: "m1", ContentKey: fp}
	}
	served := map[string]bool{}
	for c := range 4 {
		var first string
		for n := 1; n <= 3; n++ {
			status, _, rt, err := e.generateReq(context.Background(), byContent(fmt.Sprintf("fp %d", c)))
			if err != nil || status != http.StatusOK {
				t.Fatalf("content %d turn %d: %d %v", c, n, status, err)
			}
			if n == 1 {
				first = rt
			} else if rt != first {
				t.Fatalf("content %d turn %d moved from %s to %s", c, n, first, rt)
			}
		}
		served[first] = true
	}
	if len(served) != 2 {
		t.Fatalf("different contents should spread over accounts: %v", served)
	}
	if _, _, _, err := e.generateReq(withRequestID("content-detail"), byContent("fp 0")); err != nil {
		t.Fatal(err)
	}
	_, d := e.usageByRequest("content-detail")
	if d.Affinity == nil || d.Affinity.Result != AffinityHit || d.Affinity.Source != store.SessionContent {
		t.Fatalf("affinity detail: %+v", d.Affinity)
	}

	key, source := affinityKey(byContent("x"))
	if source != store.SessionContent || key == "" || key == keyOf(turn("x")) {
		t.Fatalf("content key %q source %q", key, source)
	}
	// 会话标识优先。
	if _, source := affinityKey(Request{Session: "s", SessionSource: store.SessionHeader, ContentKey: "x"}); source != store.SessionHeader {
		t.Fatalf("session should win, got %s", source)
	}
	strict := Policy{Sticky: StickyStrict}
	if !waitPrefer(strict, store.SessionHeader) || waitPrefer(strict, store.SessionContent) || waitPrefer(Policy{Sticky: StickyPreferred}, store.SessionHeader) {
		t.Fatal("waitPrefer")
	}
	// 内容指纹不当对话标识。
	if conversationID(7, byContent("x").Session) != "" {
		t.Fatal("content key leaked into the conversation id")
	}
}
