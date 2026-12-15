package relay

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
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
// 对话；按内容认的对话在严格方式下也不等绑定的账号；内容指纹也交给上游当对话标识。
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
	// 内容指纹也是交给上游的对话标识（能用上 WebSocket），和同值的会话标识不同；两样都没有时不带对话标识。
	_, _, rt, err := e.generateReq(context.Background(), byContent("fp conv"))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.up.LastHeader(rt).Get(mockupstream.ConversationHeader); got == "" || got != byContent("fp conv").conversation() ||
		got == conversationID(0, "fp conv") {
		t.Fatalf("content conversation id: %q", got)
	}
	if _, _, rt, err = e.generateReq(context.Background(), Request{Body: reqBody("m1"), Model: "m1"}); err != nil {
		t.Fatal(err)
	}
	if got := e.up.LastHeader(rt).Get(mockupstream.ConversationHeader); got != "" {
		t.Fatalf("no session and no content key should carry no conversation id: %q", got)
	}
}

// subThread 是对话 session 里子线程 thread 的一轮请求（模型 model）：会话标识是主对话的（Codex CLI 的子代理、审查）。
func subThread(session, thread, model string) Request {
	return Request{Body: reqBody(model), Model: model, Session: session, SessionSource: store.SessionCodexSubagent, Thread: thread}
}

// 子线程不分模型跟着主对话的账号，交给上游的对话标识按它自己的线程算（各用各的连接）；主对话的账号接不了时临时借号，
// 主对话的绑定不变。
func TestSubThreadFollowsConversation(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, owner, err := e.generateTurn("conv")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, _, got, err := e.generateReq(context.Background(), subThread("conv", "child-1", "m2")); err != nil || got != owner {
			t.Fatalf("子线程应跟着主对话用 %s，实际 %s %v", owner, got, err)
		}
	}
	if got := e.up.LastHeader(owner).Get(mockupstream.ConversationHeader); got != conversationID(0, "child-1") ||
		got == conversationID(0, "conv") {
		t.Fatalf("子线程交给上游的对话标识应按自己的线程算：%q", got)
	}

	// 主对话的账号长冷却（主对话自己来会改绑）：子线程只临时借号，不改主对话的绑定。
	e.relay.pool.Cooldown(withRequestID("x"), e.ids[owner], time.Now().Add(time.Hour), "quota_exhausted", "m2")
	if _, _, got, err := e.generateReq(withRequestID("sub-borrow"), subThread("conv", "child-1", "m2")); err != nil || got == owner {
		t.Fatalf("主对话的账号接不了这个模型时应借号，实际 %s %v", got, err)
	}
	if got := e.relay.affinity.get(conversationKey(turn("conv")), time.Now(), time.Hour); got != e.ids[owner] {
		t.Fatalf("子线程不应改主对话的绑定：%d", got)
	}
	if _, _, got, err := e.generateTurn("conv"); err != nil || got != owner {
		t.Fatalf("主对话应仍在 %s，实际 %s %v", owner, got, err)
	}
	_, d := e.usageByRequest("sub-borrow")
	if d.Affinity == nil || d.Affinity.Result != AffinityDiverted || d.Affinity.Source != store.SessionCodexSubagent {
		t.Fatalf("子线程借号应记临时借号、按子代理的主对话认：%+v", d.Affinity)
	}
}

// 主对话自己还没发过请求（如 codex exec review 只有审查线程发请求）：第一个子线程请求绑上，同一会话后面的子线程跟着它。
func TestSubThreadBindsNewConversation(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, first, err := e.generateReq(context.Background(), subThread("review", "child-1", "m1"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, _, got, err := e.generateReq(context.Background(), subThread("review", fmt.Sprint("child-", i), "m2")); err != nil || got != first {
			t.Fatalf("同一会话的子线程应跟着 %s，实际 %s %v", first, got, err)
		}
	}
}

// turnModel 是对话 session 用模型 model 的一轮请求。
func turnModel(session, model string) Request {
	r := turn(session)
	r.Model, r.Body = model, reqBody(model)
	return r
}

// 主对话中途换模型：新模型还没有绑定时先用对话正在用的账号，记"沿用绑定的账号"，之后两个模型都绑在它上面。
func TestStickyModelSwitchKeepsAccount(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, owner, err := e.generateTurn("conv")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, got, err := e.generateReq(withRequestID("switch-model"), turnModel("conv", "m2")); err != nil || got != owner {
		t.Fatalf("换模型后应仍用 %s，实际 %s %v", owner, got, err)
	}
	if _, d := e.usageByRequest("switch-model"); d.Affinity == nil || d.Affinity.Result != AffinityHit {
		t.Fatalf("换模型沿用对话的账号应记沿用：%+v", d.Affinity)
	}
	if got := e.relay.affinity.get(keyOf(turnModel("conv", "m2")), time.Now(), time.Hour); got != e.ids[owner] {
		t.Fatalf("新模型应绑到 %s：%d", owner, got)
	}
	for range 3 {
		if _, _, got, err := e.generateReq(context.Background(), turnModel("conv", "m2")); err != nil || got != owner {
			t.Fatalf("应一直用 %s，实际 %s %v", owner, got, err)
		}
	}
}

// 子线程先绑上对话（codex exec review 时审查线程的预热先到），主对话随后的请求用同一个账号，不再另选、改绑。
func TestMainFollowsSubThreadBinding(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, first, err := e.generateReq(context.Background(), subThread("review", "child-1", "m1"))
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, _, got, err := e.generateTurn("review"); err != nil || got != first {
			t.Fatalf("主对话应跟着子线程绑的 %s，实际 %s %v", first, got, err)
		}
		if _, _, got, err := e.generateReq(context.Background(), subThread("review", "child-1", "m1")); err != nil || got != first {
			t.Fatalf("子线程应仍用 %s，实际 %s %v", first, got, err)
		}
	}
}

// 子线程和主对话同时发预热（codex exec review）：子线程选号时对话还没有绑定，完成前主对话先绑上了，子线程不覆盖。
func TestSubThreadKeepsConcurrentBinding(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, owner, err := e.generateTurn("review")
	if err != nil {
		t.Fatal(err)
	}
	other := map[string]string{"a": "b", "b": "c", "c": "a"}[owner]
	child := subThread("review", "child-1", "m1")
	e.relay.bindAffinity(child, keyOf(child), &store.UsageAffinity{Result: AffinityNew}, e.ids[other], time.Hour)
	if got := e.relay.affinity.get(keyOf(child), time.Now(), time.Hour); got != e.ids[owner] {
		t.Fatalf("子线程不应覆盖主对话已绑的 %s：%d", owner, got)
	}
	if _, _, got, err := e.generateReq(context.Background(), child); err != nil || got != owner {
		t.Fatalf("子线程应跟着 %s，实际 %s %v", owner, got, err)
	}
}
