package relay

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/store"
)

type usageBody struct {
	Usage struct {
		Input         int64 `json:"input_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// 模拟提示缓存：同一个 Key 第一次写入、第二次命中，回给客户端的用量和用量记录都带缓存读写，三项相加等于上游的总量；
// 别的 Key 不命中；账号检测类的请求（Key ID ≤ 0）和关掉开关后不模拟。
func TestPromptCacheSimulation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a")
	e.relay.SetSimulateCache(true)
	send := func(keyID int64) usageBody {
		t.Helper()
		m := messages(opus)
		m.System = kiro.SystemPrompt{{Type: "text", Text: strings.Repeat("rule ", 2000), CacheControl: &kiro.CacheControl{Type: "ephemeral"}}}
		status, body, _, err := e.generateReq(ctx, Request{Messages: m, APIKeyID: keyID})
		if err != nil || status != 200 {
			t.Fatalf("generate: %d %v", status, err)
		}
		var u usageBody
		if err := json.Unmarshal([]byte(body), &u); err != nil {
			t.Fatal(err)
		}
		return u
	}

	first := send(7)
	if first.Usage.CacheCreation == 0 || first.Usage.CacheRead != 0 || first.Usage.Input < 1 {
		t.Fatalf("第一次应写入：%+v", first.Usage)
	}
	second := send(7)
	if second.Usage.CacheRead == 0 || second.Usage.CacheCreation != 0 {
		t.Fatalf("第二次应命中：%+v", second.Usage)
	}
	// 模拟上游的上下文占用固定是 3000（减输出），三项相加不变。
	sum := func(u usageBody) int64 { return u.Usage.Input + u.Usage.CacheRead + u.Usage.CacheCreation }
	if sum(first) != sum(second) || sum(first) < 2900 {
		t.Fatalf("三项相加应等于总量：%d %d", sum(first), sum(second))
	}
	if other := send(8); other.Usage.CacheRead != 0 {
		t.Fatalf("别的 Key 不应命中：%+v", other.Usage)
	}
	if probe := send(0); probe.Usage.CacheRead != 0 || probe.Usage.CacheCreation != 0 {
		t.Fatalf("Key ID 为 0 的不模拟：%+v", probe.Usage)
	}
	e.relay.SetSimulateCache(false)
	if off := send(7); off.Usage.CacheRead != 0 || off.Usage.CacheCreation != 0 {
		t.Fatalf("关掉后不模拟：%+v", off.Usage)
	}

	if err := e.relay.Close(ctx); err != nil {
		t.Fatal(err)
	}
	records, err := e.store.RecentUsage(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	// 新的在前：关掉后、Key 0、Key 8、第二次、第一次。
	if len(records) != 5 {
		t.Fatalf("应有 5 条用量记录，实际 %d", len(records))
	}
	hit, write := records[3], records[4]
	var d store.UsageDetail
	_ = json.Unmarshal(hit.Detail, &d)
	if hit.CachedTokens == nil || *hit.CachedTokens == 0 || d.Cache == nil || !d.Cache.Simulated {
		t.Fatalf("命中的记录：%+v %+v", hit, d.Cache)
	}
	if write.CacheWriteTokens == nil || *write.CacheWriteTokens == 0 {
		t.Fatalf("写入的记录：%+v", write)
	}
	if records[0].CachedTokens != nil || records[1].CachedTokens != nil {
		t.Fatalf("没模拟的记录缓存读写应留空：%+v %+v", records[0], records[1])
	}
}
