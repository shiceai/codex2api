package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/store"
)

// waitOverhead 等后台测量出 model 的系统提示，返回测出的值。
func waitOverhead(t *testing.T, r *Relay, model string) SystemOverhead {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, o := range r.SystemOverheads() {
			if o.Model == model {
				return o
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s 的系统提示没测出来", model)
	return SystemOverhead{}
}

// 扣除 Kiro 系统提示：开着时，第一次按上下文占用折算输入的请求触发后台测量（测量请求记一条用量，不扣），
// 之后的请求扣掉测出的值、详情里记扣了多少；有效期内不重测；关掉后不扣；测量结果落库，重启后读回。
func TestSystemOverhead(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	e.relay.SetDeductSystemPrompt(true)

	// 模拟上游的上下文占用固定是 1.5% × 200K = 3000。
	if _, _, _, err := e.generate(opus, false); err != nil {
		t.Fatal(err)
	}
	o := waitOverhead(t, e.relay, opus)
	if o.Tokens < 2900 || o.Tokens > 3000 || o.MeasuredAt == 0 {
		t.Fatalf("测出的系统提示：%+v", o)
	}
	if _, _, _, err := e.generate(opus, true); err != nil {
		t.Fatal(err)
	}
	e.relay.SetDeductSystemPrompt(false)
	if _, _, _, err := e.generate(opus, false); err != nil {
		t.Fatal(err)
	}
	if n := e.gen("a"); n != 4 {
		t.Fatalf("三次请求加一次测量，上游应收到 4 次，实际 %d", n)
	}

	if err := e.relay.Close(ctx); err != nil {
		t.Fatal(err)
	}
	records, err := e.store.RecentUsage(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 4 {
		t.Fatalf("应有 4 条用量记录，实际 %d", len(records))
	}
	// RecentUsage 新的在前：关掉后的请求、扣除后的请求、测量、第一次请求（测量和第一次请求的先后不定）。
	systemTokens := func(r *store.UsageRecord) int64 {
		var d store.UsageDetail
		_ = json.Unmarshal(r.Detail, &d)
		return d.SystemTokens
	}
	off, deducted := records[0], records[1]
	if systemTokens(off) != 0 || off.PromptTokens < 2900 {
		t.Fatalf("关掉后不扣：%+v", off)
	}
	if got := systemTokens(deducted); got != int64(o.Tokens) || deducted.PromptTokens+int64(o.Tokens) < 2900 || deducted.PromptTokens > 100 {
		t.Fatalf("扣除后的输入 %d、扣掉 %d，测出 %d", deducted.PromptTokens, got, o.Tokens)
	}
	var dd store.UsageDetail
	_ = json.Unmarshal(deducted.Detail, &dd)
	if dd.InputEstimate <= 0 {
		t.Fatalf("详情应记下本地估算的输入：%s", deducted.Detail)
	}
	measured := 0
	for _, r := range records[2:] {
		if r.APIKeyID == MeasureKeyID {
			measured++
			if systemTokens(r) != 0 || r.PromptTokens < 2900 {
				t.Fatalf("测量请求不扣：%+v", r)
			}
		}
	}
	if measured != 1 {
		t.Fatalf("应有 1 条测量请求的用量，实际 %d", measured)
	}

	// 重启后读回。
	r := New(kiro.NewClient(kiro.Options{}), e.store, e.enc)
	t.Cleanup(func() { r.Close(ctx) })
	if err := r.LoadSystemOverheads(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.SystemOverheads(); len(got) != 1 || got[0] != o {
		t.Fatalf("重启后读回：%+v，想要 %+v", got, o)
	}
}
