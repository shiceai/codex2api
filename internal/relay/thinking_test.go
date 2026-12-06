package relay

import (
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

// 省掉的思考文字：按 API Key 和签名存取，别的 Key 查不到；1 小时没用过期，用一次续期；超过总量先丢最久没用的。
func TestThinkingCache(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := newThinkingCache(1 << 20)
	c.now = func() time.Time { return now }
	c.put(1, "sig-a", "thought a")
	if got, ok := c.get(1, "sig-a"); !ok || got != "thought a" {
		t.Fatalf("存了查不到：%q %v", got, ok)
	}
	if _, ok := c.get(2, "sig-a"); ok {
		t.Fatal("别的 API Key 不应查到")
	}
	now = now.Add(50 * time.Minute)
	if _, ok := c.get(1, "sig-a"); !ok {
		t.Fatal("没到 1 小时应还在")
	}
	now = now.Add(50 * time.Minute) // 上次查询续期了，离上次用 50 分钟
	if _, ok := c.get(1, "sig-a"); !ok {
		t.Fatal("用过之后应续期")
	}
	now = now.Add(61 * time.Minute)
	if _, ok := c.get(1, "sig-a"); ok || c.order.Len() != 0 || c.bytes != 0 {
		t.Fatalf("过期后应删掉：%d 条、%d 字节", c.order.Len(), c.bytes)
	}

	small := newThinkingCache(3 * (100 + 64))
	small.now = func() time.Time { return now }
	text := strings.Repeat("x", 100)
	for _, sig := range []string{"s1", "s2", "s3"} {
		small.put(1, sig, text)
	}
	small.get(1, "s1") // s1 最近用过，s2 最久没用
	small.put(1, "s4", text)
	if _, ok := small.get(1, "s2"); ok {
		t.Fatal("超过总量应先丢最久没用的")
	}
	for _, sig := range []string{"s1", "s3", "s4"} {
		if _, ok := small.get(1, sig); !ok {
			t.Fatalf("%s 不应被丢", sig)
		}
	}
	small.put(1, "huge", strings.Repeat("y", 10_000))
	if _, ok := small.get(1, "huge"); !ok || small.order.Len() != 1 {
		t.Fatalf("超过总量的单条也留下，其余丢掉：%d 条", small.order.Len())
	}
}

// 转换前补回这个 Key 存下的思考文字；转换后按模型和设置决定带不带文字，不带时存下文字，"始终返回思考摘要"时总带。
func TestRelayThinkingDisplay(t *testing.T) {
	r := &Relay{thinking: newThinkingCache(1 << 20)}
	parse := func() *kiro.MessagesRequest {
		m, err := kiro.ParseMessagesRequest([]byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"messages":[
			{"role":"user","content":"q"},
			{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s1"},{"type":"tool_use","id":"u1","name":"Bash","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"u1","content":"done"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	r.thinking.put(7, "s1", "thought")

	other := Request{APIKeyID: 8, Messages: parse()}
	r.restoreThinking(t.Context(), &other)
	if other.Messages.Messages[1].Content[0].Thinking != "" {
		t.Fatal("别的 Key 不应补回")
	}
	req := Request{APIKeyID: 7, Messages: parse()}
	r.restoreThinking(t.Context(), &req)
	if req.Messages.Messages[1].Content[0].Thinking != "thought" {
		t.Fatal("应补回这个 Key 存下的思考文字")
	}

	built, err := kiro.BuildRequest(req.Messages)
	if err != nil {
		t.Fatal(err)
	}
	req.built = built
	r.setThinkingDisplay(&req)
	if !built.OmitsThinking() {
		t.Fatal("Opus 5.5 默认不带思考文字")
	}
	r.SetShowThinking(true)
	built, _ = kiro.BuildRequest(req.Messages)
	req.built = built
	r.setThinkingDisplay(&req)
	if built.OmitsThinking() {
		t.Fatal("始终返回思考摘要时应带文字")
	}
}
