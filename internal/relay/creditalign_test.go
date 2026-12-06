package relay

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/pricing"
	"github.com/shiceai/codex2api/internal/store"
)

// 按 credit 对齐：模拟的缓存读写按 credit 调整，记录的官方价费用 × 对齐倍率 = credit × 单价；回给客户端的用量三项
// 相加不变；详情里记对齐时的倍率、单价和对齐前的模拟值。目标超出能调的范围时调到极限、标记没对齐；关掉后不调整。
func TestCreditAlign(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	prices := pricing.New(e.store)
	// 输入 $5、读取 $0.5、5 分钟写入 $6.25、输出 $25（每百万 token）。
	read, write := int64(500_000), int64(6_250_000)
	if err := prices.SetManual(ctx, opus, pricing.Price{Rates: pricing.Rates{Input: 5_000_000, Output: 25_000_000,
		CacheRead: &read, CacheWrite: &write}}); err != nil {
		t.Fatal(err)
	}
	e.relay.SetPricing(prices)
	e.relay.SetSimulateCache(true)
	send := func() usageBody {
		t.Helper()
		m := messages(opus)
		m.System = kiro.SystemPrompt{{Type: "text", Text: strings.Repeat("rule ", 2000), CacheControl: &kiro.CacheControl{Type: "ephemeral"}}}
		status, body, _, err := e.generateReq(ctx, Request{Messages: m, APIKeyID: 7})
		if err != nil || status != 200 {
			t.Fatalf("generate: %d %v", status, err)
		}
		var u usageBody
		if err := json.Unmarshal([]byte(body), &u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	// 模拟上游每次扣 0.25 credit、总输入约 3000：单价 $0.02、对齐倍率 0.4 时目标 $0.0125，在全读（$0.0015）和全写（$0.019）之间。
	e.relay.SetCreditAlign(0.4, 0.02)
	aligned := send()
	e.relay.SetCreditAlign(0.002, 0.02) // 目标 $2.5，全写也不够
	capped := send()
	e.relay.SetCreditAlign(0, 0.02) // 没设对齐倍率：不对齐
	plain := send()
	sum := func(u usageBody) int64 { return u.Usage.Input + u.Usage.CacheRead + u.Usage.CacheCreation }
	if sum(aligned) != sum(plain) || sum(capped) != sum(plain) || aligned.Usage.Input < 1 {
		t.Fatalf("三项相加应不变：%+v %+v %+v", aligned.Usage, capped.Usage, plain.Usage)
	}
	if capped.Usage.CacheRead != 0 || capped.Usage.CacheCreation != sum(plain)-1 {
		t.Fatalf("到极限时应全部报成写入：%+v", capped.Usage)
	}

	if err := e.relay.Close(ctx); err != nil {
		t.Fatal(err)
	}
	records, err := e.store.RecentUsage(ctx, 10)
	if err != nil || len(records) != 3 {
		t.Fatalf("用量记录：%d %v", len(records), err)
	}
	detail := func(r *store.UsageRecord) *store.UsageCache {
		var d store.UsageDetail
		_ = json.Unmarshal(r.Detail, &d)
		return d.Cache
	}
	off, over, ok := records[0], records[1], records[2]
	if c := detail(ok); c == nil || !c.Aligned || c.Capped || c.SimWrite == 0 || c.AlignRate != 0.4 || c.CreditPrice != 0.02 || ok.CostNanos == nil ||
		*ok.CostNanos < 12_490_000 || *ok.CostNanos > 12_510_000 {
		t.Fatalf("对齐后的费用应约 $0.0125：%v %+v", ok.CostNanos, detail(ok))
	}
	if c := detail(over); c == nil || !c.Aligned || !c.Capped {
		t.Fatalf("到极限的应标记没对齐：%+v", detail(over))
	}
	if c := detail(off); c == nil || c.Aligned {
		t.Fatalf("关掉后不对齐：%+v", detail(off))
	}
}
