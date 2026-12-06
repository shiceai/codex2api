package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// 测试用的模型：模拟上游的默认目录里都有。
const (
	sonnet = "claude-sonnet-4.5"
	haiku  = "claude-haiku-4.5"
	opus   = "claude-opus-5.5"
)

type env struct {
	t     *testing.T
	relay *Relay
	up    *mockupstream.Upstream
	base  string // 模拟上游的地址
	store *store.Store
	enc   *cryptox.Cipher
	ids   map[string]int64 // API Key → 账号 ID
}

// newEnv 构造 relay 和模拟上游，accounts 是各账号的 API Key，按顺序入库。账号没有模型目录（什么模型都放行），
// 要目录的测试用 setCatalog。
func newEnv(t *testing.T, accounts ...string) *env {
	t.Helper()
	up := mockupstream.New()
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	enc, err := cryptox.New([]byte("test-key-material"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, up: up, base: srv.URL, store: st, enc: enc, ids: map[string]int64{}}
	for _, key := range accounts {
		a := &store.Account{Email: key + "@example.com", APIKey: key, MachineID: kiro.MachineID(key)}
		if err := st.CreateAccount(context.Background(), enc, a); err != nil {
			t.Fatal(err)
		}
		e.ids[key] = a.ID
	}
	client := kiro.NewClient(kiro.Options{RuntimeBase: srv.URL, ManagementBase: srv.URL, VersionURL: srv.URL + "/metadata"})
	e.relay = New(client, st, enc)
	t.Cleanup(func() { e.relay.Close(context.Background()) })
	// 这些测试发的是同样的请求，靠轮询分散到不同账号；会话粘性另有测试（affinity_test.go）。
	// 换号次数用完时立即返回，不等冷却；等冷却另有测试（TestCooldownWait）。
	p := e.relay.Policy()
	p.Sticky = StickyOff
	p.CooldownWait = 0
	e.relay.SetPolicy(p)
	if err := e.relay.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e
}

func catalogJSON(models ...string) string {
	catalog := make([]kiro.ModelInfo, 0, len(models))
	for _, m := range models {
		catalog = append(catalog, kiro.ModelInfo{ID: m, MaxInputTokens: 200000})
	}
	return kiro.MarshalModels(catalog)
}

// setCatalog 给账号写入模型目录并重新加载号池。
func (e *env) setCatalog(key string, models ...string) {
	e.t.Helper()
	if err := e.store.UpdateAccountModels(context.Background(), e.ids[key], catalogJSON(models...)); err != nil {
		e.t.Fatal(err)
	}
	if err := e.relay.Reload(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// messages 是一条只有一句用户消息的请求。
func messages(model string) *kiro.MessagesRequest {
	return &kiro.MessagesRequest{Model: model, MaxTokens: 100,
		Messages: []kiro.Message{{Role: "user", Content: kiro.Content{{Type: "text", Text: "hi"}}}}}
}

// generate 发一次请求并读完、关闭响应，返回状态码、响应体和服务账号的 Key。
func (e *env) generate(model string, stream bool) (int, string, string, error) {
	e.t.Helper()
	return e.generateReq(context.Background(), Request{Messages: messages(model), Stream: stream})
}

func (e *env) generateReq(ctx context.Context, req Request) (int, string, string, error) {
	e.t.Helper()
	resp, err := e.relay.Generate(ctx, req)
	if err != nil {
		return 0, "", "", err
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Close()
	return resp.Status, string(out), e.account(resp.call.lease.Account.ID), nil
}

func (e *env) account(id int64) string {
	for key, v := range e.ids {
		if v == id {
			return key
		}
	}
	return fmt.Sprintf("unknown(%d)", id)
}

// gen 返回账号的生成请求次数。
func (e *env) gen(key string) int {
	n, _ := e.up.Calls(key)
	return n
}

// servedBy 连续请求 n 次，返回各账号服务的次数。
func (e *env) servedBy(model string, n int) map[string]int {
	e.t.Helper()
	got := map[string]int{}
	for i := 0; i < n; i++ {
		status, _, key, err := e.generate(model, false)
		if err != nil || status != http.StatusOK {
			e.t.Fatalf("第 %d 次请求 %s 失败：%d %v", i+1, model, status, err)
		}
		got[key]++
	}
	return got
}

// relayError 断言 err 是 *Error 并返回它。
func relayError(t *testing.T, err error) *Error {
	t.Helper()
	var re *Error
	if !errors.As(err, &re) {
		t.Fatalf("应返回 *Error，实际 %T %v", err, err)
	}
	return re
}

func TestGenerateRetryAndFailover(t *testing.T) {
	cases := []struct {
		name   string
		script []int
	}{
		{"Key 无效换号", []int{mockupstream.InvalidKey}},
		{"额度耗尽换号", []int{mockupstream.QuotaExhausted}},
		{"限流换号", []int{mockupstream.RateLimited}},
		{"容量不足换号", []int{mockupstream.Capacity}},
		{"5xx 换号", []int{500}},
		{"版本太旧换号", []int{mockupstream.VersionTooOld}},
		{"连接断开换号", []int{mockupstream.DropConn}},
		{"200 但第一帧是错误，同样换号", []int{mockupstream.FirstFrameError}},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				e := newEnv(t, "a", "b")
				p := e.relay.Policy()
				p.RateLimitRetryDelay = 0
				e.relay.SetPolicy(p)
				e.up.Script("a", tc.script...)
				status, body, key, err := e.generate(sonnet, stream)
				if err != nil || status != http.StatusOK || key != "b" {
					t.Fatalf("期望 b 返回 200，实际 %s %d %v %s", key, status, err, body)
				}
				if !strings.Contains(body, "from b (") {
					t.Fatalf("响应体应是 b 的回复：%s", body)
				}
				if e.gen("a") != 1 || e.gen("b") != 1 {
					t.Fatalf("a、b 各应调用 1 次，实际 %d %d", e.gen("a"), e.gen("b"))
				}
			})
		}
	}
}

// 冷却按"账号 × 模型"：限流、5xx 只冷却出错的模型；额度耗尽冷却账号的全部模型。
func TestCooldownScope(t *testing.T) {
	for _, tc := range []struct {
		code      int
		allModels bool
	}{{mockupstream.RateLimited, false}, {500, false}, {mockupstream.QuotaExhausted, true}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			e := newEnv(t, "a", "b")
			p := e.relay.Policy()
			p.RateLimitRetryDelay = 0
			e.relay.SetPolicy(p)
			e.setCatalog("a", sonnet, haiku)
			e.setCatalog("b", sonnet, haiku)
			e.up.Script("a", tc.code)
			if _, _, key, _ := e.generate(sonnet, false); key != "b" {
				t.Fatalf("应换到 b，实际 %s", key)
			}
			if got := e.servedBy(sonnet, 3); got["a"] != 0 {
				t.Fatalf("a 的 %s 冷却中不应再被选中，实际 %v", sonnet, got)
			}
			got := e.servedBy(haiku, 4)
			if tc.allModels && got["a"] != 0 {
				t.Fatalf("额度耗尽时 a 的其它模型也应冷却，实际 %v", got)
			}
			if !tc.allModels && (got["a"] == 0 || got["b"] == 0) {
				t.Fatalf("其它模型不受影响，应在两个账号间轮询，实际 %v", got)
			}
		})
	}
}

// 额度耗尽、上游没给恢复时间：冷却到账号额度快照里的重置时间；没有快照时冷却 quotaCooldown。
func TestQuotaCooldownUntilReset(t *testing.T) {
	e := newEnv(t, "a", "b")
	reset := time.Now().Add(72 * time.Hour)
	raw := fmt.Sprintf(`{"nextDateReset":%d,"usageBreakdownList":[{"resourceType":"CREDIT","currentUsage":100,"usageLimit":100}]}`, reset.Unix())
	if err := e.store.SetAccountSubscription(context.Background(), e.ids["a"], raw); err != nil {
		t.Fatal(err)
	}
	if err := e.relay.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.up.Script("a", mockupstream.QuotaExhausted)
	e.up.Script("b", mockupstream.QuotaExhausted)
	_, _, _, err := e.generate(sonnet, false)
	if re := relayError(t, err); re.Status != http.StatusTooManyRequests {
		t.Fatalf("都额度耗尽时应返回 429，实际 %d", re.Status)
	}
	cds := e.relay.Cooldowns()
	if left := time.Until(cds[e.ids["a"]][0].Until); left < 71*time.Hour || left > 72*time.Hour {
		t.Fatalf("a 应冷却到额度重置（约 72 小时），实际 %v", left)
	}
	if left := time.Until(cds[e.ids["b"]][0].Until); left < quotaCooldown-time.Minute || left > quotaCooldown {
		t.Fatalf("b 没有额度快照，应冷却 %v，实际 %v", quotaCooldown, left)
	}
}

// 全部限流：返回 429 和最早恢复时间；之后全部冷却中时直接返回 429，不再打上游。
func TestAllAccountsLimited(t *testing.T) {
	e := newEnv(t, "a", "b")
	p := e.relay.Policy()
	p.RateLimitRetryDelay = 0
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.Capacity)
	e.up.Script("b", mockupstream.Capacity)
	_, _, _, err := e.generate(sonnet, false)
	re := relayError(t, err)
	if re.Status != http.StatusTooManyRequests || re.RetryAfter < 9*time.Second || re.RetryAfter > 11*time.Second {
		t.Fatalf("全部容量不足时应返回 429 和约 10 秒的 Retry-After，实际 %d %v", re.Status, re.RetryAfter)
	}
	_, _, _, err = e.generate(sonnet, false)
	if re := relayError(t, err); re.Status != http.StatusTooManyRequests || !errors.Is(err, ErrNoAccount) {
		t.Fatalf("全部冷却中时应直接返回 429，实际 %d %v", re.Status, err)
	}
	if e.gen("a") != 1 {
		t.Fatalf("冷却中不应再调用上游，a 被调用 %d 次", e.gen("a"))
	}
}

func TestNoAccount(t *testing.T) {
	e := newEnv(t)
	_, _, _, err := e.generate(sonnet, false)
	if re := relayError(t, err); re.Status != http.StatusServiceUnavailable || !errors.Is(err, ErrNoAccount) {
		t.Fatalf("没有账号时应返回 503（ErrNoAccount），实际 %d %v", re.Status, err)
	}
}

// 最多尝试 MaxAttempts 个账号，可配置；全是 5xx 时返回 503。
func TestMaxAttempts(t *testing.T) {
	for _, attempts := range []int{3, 2} {
		e := newEnv(t, "a", "b", "c", "d")
		p := DefaultPolicy()
		p.MaxAttempts = attempts
		e.relay.SetPolicy(p)
		for _, k := range []string{"a", "b", "c", "d"} {
			e.up.Script(k, 500)
		}
		_, _, _, err := e.generate(sonnet, false)
		if re := relayError(t, err); re.Status != http.StatusServiceUnavailable {
			t.Fatalf("全部 5xx 时应返回 503，实际 %d", re.Status)
		}
		total := 0
		for _, k := range []string{"a", "b", "c", "d"} {
			total += e.gen(k)
		}
		if total != attempts {
			t.Fatalf("最多尝试 %d 个账号，实际调用 %d 次", attempts, total)
		}
	}
}

// 请求本身的错误（4xx）不换号，保留状态码和上游说明，并记一条用量。
func TestClientErrorReturned(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.up.Script("a", mockupstream.BadRequest)
	ctx := logx.WithRequestID(context.Background(), "req-400")
	_, err := e.relay.Generate(ctx, Request{Messages: messages(sonnet)})
	re := relayError(t, err)
	if re.Status != http.StatusBadRequest || re.Code != "INVALID_ARGUMENT" || re.Message != "Improperly formed request." {
		t.Fatalf("应返回 400 和上游说明，实际 %+v", re)
	}
	if e.gen("b") != 0 {
		t.Fatalf("400 不应换号，b 被调用了 %d 次", e.gen("b"))
	}
	if err := e.relay.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, _ := e.store.RecentUsage(context.Background(), 10)
	if len(records) != 1 || records[0].StatusCode != 400 || records[0].RequestID != "req-400" || records[0].AccountID != e.ids["a"] {
		t.Fatalf("应记一条 400 的用量：%+v", records)
	}
}

// 请求本身转换不了（比如没有用户消息）：不选号、不发上游，返回 400 并记一条用量。
func TestInvalidRequestRejectedLocally(t *testing.T) {
	e := newEnv(t, "a")
	_, err := e.relay.Generate(context.Background(), Request{Messages: &kiro.MessagesRequest{Model: sonnet}})
	if re := relayError(t, err); re.Status != http.StatusBadRequest {
		t.Fatalf("应返回 400，实际 %+v", re)
	}
	if e.gen("a") != 0 {
		t.Fatal("不应发往上游")
	}
	if err := e.relay.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, _ := e.store.RecentUsage(context.Background(), 10)
	if len(records) != 1 || records[0].StatusCode != 400 || !strings.Contains(string(records[0].Detail), KindInvalidRequest) {
		t.Fatalf("应记一条本地拒绝的用量：%+v", records)
	}
}

// 403：账号被停用的停用账号、不换号；Key 无效的停用账号、换号；其它 403 不换号也不动账号。不换号的改写成 503。
func TestForbiddenHandling(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		disabled string // 期望的停用原因，空表示不停用
		retried  bool   // 本次请求是否换号
	}{
		{"账号被停用", mockupstream.Suspended, ReasonSuspended, false},
		{"Key 无效", mockupstream.InvalidKey, ReasonInvalidKey, true},
		{"原因不明", mockupstream.Forbidden, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "a", "b")
			var events []Event
			e.relay.SetEventHandler(func(ev Event) { events = append(events, ev) })
			e.up.Script("a", tc.code)
			status, _, key, err := e.generate(sonnet, false)
			if tc.retried {
				if err != nil || status != http.StatusOK || key != "b" {
					t.Fatalf("应换到 b 成功：%d %s %v", status, key, err)
				}
			} else {
				if re := relayError(t, err); re.Status != http.StatusServiceUnavailable || strings.Contains(re.Message, "suspended") {
					t.Fatalf("403 应改写成 503 且不带上游细节，实际 %+v", re)
				}
				if e.gen("b") != 0 {
					t.Fatalf("不应在本次请求里换号，b 被调用 %d 次", e.gen("b"))
				}
			}
			acc, _ := e.store.GetAccount(context.Background(), e.enc, e.ids["a"])
			if tc.disabled == "" {
				if acc.Status != store.StatusEnabled || len(events) != 0 {
					t.Fatalf("不应停用 a：%s %v", acc.Status, events)
				}
				return
			}
			if acc.Status != store.StatusDisabled || acc.DisabledReason != tc.disabled {
				t.Fatalf("应停用 a 并记原因 %q，实际 %s %q", tc.disabled, acc.Status, acc.DisabledReason)
			}
			want := EventAccountBanned
			if tc.code == mockupstream.InvalidKey {
				want = EventTokenInvalid
			}
			if len(events) != 1 || events[0].Type != want || events[0].AccountID != e.ids["a"] {
				t.Fatalf("应发出 %s 事件：%+v", want, events)
			}
			if got := e.servedBy(sonnet, 2); got["a"] != 0 {
				t.Fatalf("停用后不应再选 a：%v", got)
			}
		})
	}
}

// 版本太旧：刷新官方版本号（控制面声明的 IDE 版本）后换号重试。
func TestVersionUnsupportedRefreshesVersion(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.up.Version = "3.1.4"
	e.up.Script("a", mockupstream.VersionTooOld)
	if status, _, key, err := e.generate(sonnet, false); err != nil || status != http.StatusOK || key != "b" {
		t.Fatalf("应换到 b 成功：%d %s %v", status, key, err)
	}
	if v := e.relay.Client().Version(); v != "3.1.4" {
		t.Fatalf("应换成官方最新版本号，实际 %s", v)
	}
	// 数据面声明的是 CLI 版本，不跟着 IDE 版本号变。
	if ua := e.up.LastHeader("b").Get("User-Agent"); !strings.Contains(ua, "appVersion-"+kiro.DefaultVersion) {
		t.Fatalf("数据面应声明 CLI 版本：%s", ua)
	}
	if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("版本太旧不冷却账号：%+v", cds)
	}
}

// 限流不带恢复时间：冷却从 RateLimitBase 起，同一账号连续触发翻倍。
func TestTransientRateLimitBackoff(t *testing.T) {
	e := newEnv(t, "a")
	p := DefaultPolicy()
	p.RateLimitBase, p.RateLimitMax = 300*time.Millisecond, 2*time.Second
	p.CooldownWait = 0        // 冷却很短，开着等冷却就会等到再试
	p.RateLimitRetryDelay = 0 // 这里只验退避时长，不要额外的换号间隔
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.RateLimited, mockupstream.RateLimited)

	cooldownOfA := func() time.Duration {
		t.Helper()
		cds := e.relay.Cooldowns()[e.ids["a"]]
		if len(cds) != 1 {
			t.Fatalf("a 应有一条冷却：%+v", cds)
		}
		return time.Until(cds[0].Until)
	}
	_, _, _, err := e.generate(sonnet, false)
	if re := relayError(t, err); re.Status != http.StatusTooManyRequests {
		t.Fatalf("唯一的账号被限流时应返回 429，实际 %d", re.Status)
	}
	if d := cooldownOfA(); d > 300*time.Millisecond || d < 200*time.Millisecond {
		t.Fatalf("第一次应冷却约 300ms，实际 %v", d)
	}
	time.Sleep(350 * time.Millisecond)
	_, _, _, _ = e.generate(sonnet, false)
	if d := cooldownOfA(); d > 600*time.Millisecond || d < 450*time.Millisecond {
		t.Fatalf("连续第二次应冷却约 600ms，实际 %v", d)
	}
}

// 限流（不带恢复时间）换下一个账号前先等 RateLimitRetryDelay，不一秒内把每个号都打一遍。
func TestTransientRateLimitRetryDelay(t *testing.T) {
	e := newEnv(t, "a", "b")
	p := DefaultPolicy()
	p.RateLimitRetryDelay = 300 * time.Millisecond
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.RateLimited)

	start := time.Now()
	status, _, _, err := e.generate(sonnet, false)
	elapsed := time.Since(start)
	if err != nil || status != http.StatusOK {
		t.Fatalf("a 限流后应换 b 成功：%d %v", status, err)
	}
	if e.gen("b") != 1 {
		t.Fatalf("应换到 b，b 被调用 %d 次", e.gen("b"))
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("限流换号前应等约 300ms，总耗时 %v 偏短", elapsed)
	}
}

func TestRateLimitRetryDelayCanceled(t *testing.T) {
	e := newEnv(t, "a")
	p := DefaultPolicy()
	p.RateLimitRetryDelay = 5 * time.Second
	e.relay.SetPolicy(p)
	e.up.Script("a", mockupstream.RateLimited)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	resp, err := e.relay.Generate(ctx, Request{Messages: messages(sonnet)})
	if resp != nil {
		resp.Close()
	}
	if err == nil {
		t.Fatal("取消后应返回错误")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("取消后应立即返回，实际等了 %v", elapsed)
	}
}

// 响应关闭时归还并发名额。
func TestResponseCloseReleasesSlot(t *testing.T) {
	e := newEnv(t, "a")
	resp, err := e.relay.Generate(context.Background(), Request{Messages: messages(sonnet)})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.relay.pool.InFlight(e.ids["a"]); n != 1 {
		t.Fatalf("读响应期间应占 1 个名额，实际 %d", n)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	if n := e.relay.pool.InFlight(e.ids["a"]); n != 0 {
		t.Fatalf("关闭后应归还名额，实际 %d", n)
	}
}

// 请求头带账号的 Key 和由它派生的设备标识；请求体的模型是规范化后的 Kiro 模型 ID，响应里回客户端写的模型名。
func TestRequestShapePerAccount(t *testing.T) {
	e := newEnv(t, "a")
	status, body, _, err := e.generateReq(context.Background(), Request{Messages: messages("claude-sonnet-4-5-20250929"), RequestModel: "my-alias"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("%d %v", status, err)
	}
	h := e.up.LastHeader("a")
	if h.Get("Authorization") != "Bearer a" || h.Get("Tokentype") != "API_KEY" || h.Get("X-Amz-Target") == "" {
		t.Fatalf("请求头不对：%v", h)
	}
	if !strings.Contains(body, "(claude-sonnet-4.5)") || !strings.Contains(body, `"model":"my-alias"`) {
		t.Fatalf("应发规范化后的模型、回客户端写的模型名：%s", body)
	}
}

func TestUsageRecordedOnClose(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", http.StatusOK, mockupstream.WithTokenUsage, mockupstream.BadRequest)
	cases := []struct {
		reqID  string
		stream bool
		status int
	}{
		{"req-plain", false, 200},
		{"req-stream", true, 200},
		{"req-error", false, 400},
	}
	for _, tc := range cases {
		ctx := logx.WithRequestID(context.Background(), tc.reqID)
		req := Request{Messages: messages(opus), Stream: tc.stream, APIKeyID: 9}
		req.Messages.OutputConfig = &kiro.OutputConfig{Effort: "high"}
		resp, err := e.relay.Generate(ctx, req)
		if tc.status != 200 {
			if err == nil {
				t.Fatalf("请求 %s 应失败", tc.reqID)
			}
			continue // 失败的请求由 relay 记用量
		}
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Close()
		resp.Close()
	}

	// 关闭执行层会写完排队的记录，之后直接查库。
	if err := e.relay.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, err := e.store.RecentUsage(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(cases) {
		t.Fatalf("应有 %d 条用量记录（重复 Close 不重复记），实际 %d", len(cases), len(records))
	}
	byID := map[string]*store.UsageRecord{}
	for _, r := range records {
		byID[r.RequestID] = r
	}
	for _, tc := range cases {
		r := byID[tc.reqID]
		if r == nil {
			t.Fatalf("缺少请求 %s 的用量记录", tc.reqID)
		}
		if r.StatusCode != tc.status || r.Stream != tc.stream || r.AccountID != e.ids["a"] || r.APIKeyID != 9 ||
			r.ResolvedModel != opus || r.Reasoning != "high" || r.Protocol != store.ProtocolAnthropic {
			t.Fatalf("请求 %s 的用量记录不对：%+v", tc.reqID, r)
		}
		if (r.FirstTokenMs != nil) != tc.stream {
			t.Fatalf("请求 %s 的首字延迟不对：%v", tc.reqID, r.FirstTokenMs)
		}
	}
	// 非流式：上游没报 token，输入按上下文百分比（1.5% × 200K = 3000 减输出）估算，缓存读写留空；credit 记上。
	plain := byID["req-plain"]
	if plain.PromptTokens < 2900 || plain.PromptTokens > 3000 || plain.CachedTokens != nil || plain.CacheWriteTokens != nil ||
		plain.Credits == nil || *plain.Credits != 0.25 {
		t.Fatalf("估算用量不对：%+v", plain)
	}
	// 流式：上游报了 tokenUsage，输入含缓存读写。
	st := byID["req-stream"]
	if st.PromptTokens != 60 || st.OutputTokens != 7 || st.TotalTokens != 67 || st.CachedTokens == nil || *st.CachedTokens != 20 ||
		st.CacheWriteTokens == nil || *st.CacheWriteTokens != 10 || *st.FirstTokenMs > st.LatencyMs {
		t.Fatalf("上游报的用量不对：%+v", st)
	}
	if byID["req-error"].Credits != nil || byID["req-error"].TotalTokens != 0 {
		t.Fatalf("失败的请求没有用量：%+v", byID["req-error"])
	}
}

// 没有账号的目录里有请求的模型：刷新一次目录（限频），刷新后有了就能请求；仍没有返回 ErrModelNotFound。
func TestUnknownModelRefreshesCatalog(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", sonnet)
	e.up.SetCatalog("a", sonnet, "claude-opus-5.5")

	status, body, _, err := e.generate("claude-opus-5.5", false)
	if err != nil || status != http.StatusOK || !strings.Contains(body, "(claude-opus-5.5)") {
		t.Fatalf("刷新目录后应能请求新模型：%d %v %s", status, err, body)
	}
	acc, err := e.store.GetAccount(context.Background(), e.enc, e.ids["a"])
	if err != nil || !strings.Contains(acc.ModelsJSON, "claude-opus-5.5") {
		t.Fatalf("刷新后的目录应落库：%v %v", acc, err)
	}

	// 限频期间再遇到未知模型不再刷新。
	if _, _, _, err := e.generate("claude-opus-9", false); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("应返回 ErrModelNotFound，实际 %v", err)
	}
	if _, ok := e.relay.LookupModel(context.Background(), nil, "claude-opus-9"); ok {
		t.Fatal("不存在的模型不应找到")
	}
	if _, control := e.up.Calls("a"); control != 1 {
		t.Fatalf("限频期间只应刷新 1 次，实际 %d 次", control)
	}

	// 过了限频间隔可以再刷新。
	e.relay.catalogMu.Lock()
	e.relay.lastCatalogRefresh = time.Now().Add(-catalogRefreshInterval)
	e.relay.catalogMu.Unlock()
	e.up.SetCatalog("a", sonnet, "claude-opus-5.5", "claude-opus-9")
	if m, ok := e.relay.LookupModel(context.Background(), nil, "claude-opus-9"); !ok || m.ID != "claude-opus-9" {
		t.Fatalf("间隔过后查模型应触发刷新并找到新模型，实际 %+v %v", m, ok)
	}
}
