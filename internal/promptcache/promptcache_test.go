package promptcache

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

const model = "claude-sonnet-5.5"

var (
	ephemeral = &kiro.CacheControl{Type: "ephemeral"}
	oneHour   = &kiro.CacheControl{Type: "ephemeral", TTL: "1h"}
)

// words 是约 n 个 token 的文字（本地估算按 4 个字符一个 token）。
func words(seed string, n int) string { return strings.Repeat(seed[:4], n) }

func text(s string, cc *kiro.CacheControl) kiro.Block {
	return kiro.Block{Type: "text", Text: s, CacheControl: cc}
}

// conversation 是 Claude Code 式的请求：工具、system（最后一块打断点）、若干轮消息，最后一条消息的最后一块打断点。
func conversation(turns ...string) *kiro.MessagesRequest {
	req := &kiro.MessagesRequest{
		Model:  model,
		Tools:  []kiro.Tool{{Name: "read", Description: words("tool", 800), InputSchema: json.RawMessage(`{"type":"object"}`)}},
		System: kiro.SystemPrompt{text(words("syst", 1000), ephemeral)},
	}
	for i, t := range turns {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		req.Messages = append(req.Messages, kiro.Message{Role: role, Content: kiro.Content{text(t, nil)}})
	}
	last := &req.Messages[len(req.Messages)-1].Content[0]
	last.CacheControl = ephemeral
	return req
}

func plan(t *testing.T, c *Cache, scope string, req *kiro.MessagesRequest, now time.Time) *Plan {
	t.Helper()
	p := c.Plan(scope, req.Model, req, now)
	if p == nil {
		t.Fatal("没有模拟结果")
	}
	return p
}

// 多轮增长：第一轮全部写入；之后每轮读到上一轮为止的前缀，只写新增的部分；没提交（请求失败）的不算写过。
func TestConversationGrows(t *testing.T) {
	c := New(0)
	now := time.Now()
	r1 := conversation(words("aaaa", 2000))
	p1 := plan(t, c, "k1", r1, now)
	if p1.Read != 0 || p1.Write != p1.Total || p1.Write1h != 0 {
		t.Fatalf("第一轮应全部写入：%+v", p1)
	}
	if again := plan(t, c, "k1", r1, now); again.Read != 0 {
		t.Fatalf("没提交的不算写过：%+v", again)
	}
	c.Commit(p1)

	r2 := conversation(words("aaaa", 2000), "OK", words("bbbb", 500))
	p2 := plan(t, c, "k1", r2, now.Add(time.Minute))
	if p2.Read != p1.Total || p2.Write != p2.Total-p1.Total {
		t.Fatalf("第二轮应读到第一轮为止：%+v（第一轮 %d）", p2, p1.Total)
	}
	c.Commit(p2)
	if p := plan(t, c, "k1", r2, now.Add(2*time.Minute)); p.Read != p2.Total || p.Write != 0 {
		t.Fatalf("原样重发应全部命中：%+v", p)
	}
	s := p2.Shares()
	if !s.On || s.Read+s.Write+s.Write1h < 0.999 || s.Read < 0.5 {
		t.Fatalf("占比：%+v", s)
	}
}

// 范围：不同 API Key、不同模型互不命中。
func TestScope(t *testing.T) {
	c := New(0)
	now := time.Now()
	req := conversation(words("aaaa", 2000))
	c.Commit(plan(t, c, "k1", req, now))
	if p := plan(t, c, "k2", req, now); p.Read != 0 {
		t.Fatalf("别的 Key 不应命中：%+v", p)
	}
	other := *req
	other.Model = "claude-opus-5.5"
	if p := c.Plan("k1", other.Model, &other, now); p.Read != 0 {
		t.Fatalf("别的模型不应命中：%+v", p)
	}
}

// 失效分层：改工具定义全部失效；改 system 只保住工具；改 tool_choice、思考参数只让消息部分失效。
func TestInvalidation(t *testing.T) {
	now := time.Now()
	base := func() *kiro.MessagesRequest {
		r := conversation(words("aaaa", 2000))
		r.Tools[0].CacheControl = ephemeral // 工具定义末尾也打断点
		return r
	}
	toolsEnd := func(c *Cache, r *kiro.MessagesRequest) int {
		return positions("k", model, r)[0].tokens
	}
	systemEnd := func(r *kiro.MessagesRequest) int {
		return positions("k", model, r)[1].tokens
	}
	cases := []struct {
		name   string
		change func(r *kiro.MessagesRequest)
		read   func(c *Cache, r *kiro.MessagesRequest) int
	}{
		{"工具定义", func(r *kiro.MessagesRequest) { r.Tools[0].Description += "x" }, func(*Cache, *kiro.MessagesRequest) int { return 0 }},
		{"system", func(r *kiro.MessagesRequest) { r.System[0].Text += "x" }, toolsEnd},
		{"tool_choice", func(r *kiro.MessagesRequest) { r.ToolChoice = json.RawMessage(`{"type":"none"}`) },
			func(_ *Cache, r *kiro.MessagesRequest) int { return systemEnd(r) }},
		{"思考参数", func(r *kiro.MessagesRequest) { r.Thinking = &kiro.Thinking{Type: "adaptive"} },
			func(_ *Cache, r *kiro.MessagesRequest) int { return systemEnd(r) }},
		{"只改断点位置", func(r *kiro.MessagesRequest) { r.System[0].CacheControl = nil },
			func(_ *Cache, r *kiro.MessagesRequest) int { return positions("k", model, r)[2].tokens }},
	}
	for _, tc := range cases {
		c := New(0)
		c.Commit(plan(t, c, "k", base(), now))
		r := base()
		tc.change(r)
		if got, want := plan(t, c, "k", r, now).Read, tc.read(c, r); got != want {
			t.Errorf("改%s：命中 %d，想要 %d", tc.name, got, want)
		}
	}
}

// 过期：5 分钟没用就失效，命中会续期；1 小时的断点写入按 1 小时档算，在 5 分钟之后仍能命中。
func TestExpiryAndTTL(t *testing.T) {
	c := New(0)
	now := time.Now()
	req := conversation(words("aaaa", 2000))
	c.Commit(plan(t, c, "k", req, now))
	p := plan(t, c, "k", req, now.Add(4*time.Minute))
	if p.Read == 0 {
		t.Fatal("4 分钟内应命中")
	}
	c.Commit(p) // 续期到 4+5 分钟
	if p := plan(t, c, "k", req, now.Add(8*time.Minute)); p.Read == 0 {
		t.Fatal("命中后应续期")
	}
	if p := plan(t, c, "k", req, now.Add(10*time.Minute)); p.Read != 0 {
		t.Fatal("超过 5 分钟没用应失效")
	}

	c = New(0)
	long := conversation(words("aaaa", 2000))
	long.System[0].CacheControl = oneHour
	p = plan(t, c, "k", long, now)
	sysEnd := positions("k", model, long)[1].tokens
	if p.Write1h != sysEnd || p.Write != p.Total-sysEnd {
		t.Fatalf("1 小时档写到 system 为止：%+v（system 末尾 %d）", p, sysEnd)
	}
	c.Commit(p)
	if p := plan(t, c, "k", long, now.Add(30*time.Minute)); p.Read != sysEnd {
		t.Fatalf("30 分钟后只有 1 小时的条目还在：%+v", p)
	}
}

// 回看 20 个位置：一轮加了 20 块以上的文字时找不到上一轮的条目；连续的工具调用、工具结果各算一个位置。
func TestLookback(t *testing.T) {
	now := time.Now()
	grow := func(blocks []kiro.Block) (*Plan, int) {
		c := New(0)
		r1 := conversation(words("aaaa", 2000))
		c.Commit(plan(t, c, "k", r1, now))
		r2 := conversation(words("aaaa", 2000))
		r2.Messages[0].Content[0].CacheControl = nil
		r2.Messages = append(r2.Messages, kiro.Message{Role: "assistant", Content: blocks})
		r2.Messages = append(r2.Messages, kiro.Message{Role: "user", Content: kiro.Content{text("next", ephemeral)}})
		return plan(t, c, "k", r2, now), positions("k", model, r1)[len(positions("k", model, r1))-1].tokens
	}
	var many, calls []kiro.Block
	for i := 0; i < 25; i++ {
		many = append(many, text(words("cccc", 10)+string(rune('a'+i)), nil))
		calls = append(calls, kiro.Block{Type: "tool_use", ID: string(rune('a' + i)), Name: "read", Input: json.RawMessage(`{}`)})
	}
	// 消息部分找不到上一轮的条目，system 上的断点照样命中。
	if p, _ := grow(many); p.Read != positions("k", model, conversation("x"))[1].tokens {
		t.Fatalf("加了 25 块文字应只命中到 system：%+v", p)
	}
	if p, prev := grow(calls); p.Read != prev {
		t.Fatalf("25 个连续工具调用算一个位置，应命中上一轮：%+v（上一轮 %d）", p, prev)
	}
}

// 最小长度：不够模型最小长度的断点不缓存；顶层 cache_control 放在最后一个能缓存的块上。
func TestMinimumAndAuto(t *testing.T) {
	c := New(0)
	now := time.Now()
	short := &kiro.MessagesRequest{Model: model, Messages: []kiro.Message{{Role: "user", Content: kiro.Content{text(words("aaaa", 100), ephemeral)}}}}
	if p := plan(t, c, "k", short, now); p.Write != 0 || p.Read != 0 || !p.Shares().On {
		t.Fatalf("不到 512 token 不缓存，但算模拟过：%+v", p)
	}
	auto := &kiro.MessagesRequest{Model: model, CacheControl: ephemeral, Messages: []kiro.Message{
		{Role: "user", Content: kiro.Content{text(words("aaaa", 2000), nil)}},
		{Role: "assistant", Content: kiro.Content{{Type: "thinking", Thinking: "hmm"}}},
	}}
	if p := plan(t, c, "k", auto, now); p.Write != positions("k", model, auto)[0].tokens {
		t.Fatalf("自动断点应跳过思考块，落在用户消息上：%+v", p)
	}
	for m, want := range map[string]int{"claude-opus-5.5": 512, "claude-sonnet-4.5": 1024, "claude-haiku-4.5": 4096,
		"claude-opus-4.7": 2048, "claude-sonnet-5": 1024, "claude-fable-5.2": 512, "gpt-5": 1024} {
		if got := MinTokens(m); got != want {
			t.Errorf("%s 的最小长度 %d，想要 %d", m, got, want)
		}
	}
}

// 存盘读回：没过期的条目读回后照样命中；不是缓存表的文件报错。
func TestSaveLoad(t *testing.T) {
	c := New(0)
	now := time.Now()
	req := conversation(words("aaaa", 2000))
	c.Commit(plan(t, c, "k", req, now))
	path := filepath.Join(t.TempDir(), "prompt-cache.bin")
	if n, err := c.Save(path); err != nil || n != 2 {
		t.Fatalf("save: %d %v", n, err)
	}
	d := New(0)
	if n, err := d.Load(path); err != nil || n != 2 {
		t.Fatalf("load: %d %v", n, err)
	}
	if p := plan(t, d, "k", req, now); p.Read != p.Total {
		t.Fatalf("读回后应命中：%+v", p)
	}
	if n, err := New(0).Load(filepath.Join(t.TempDir(), "missing")); n != 0 || err != nil {
		t.Fatalf("没有文件：%d %v", n, err)
	}
}
