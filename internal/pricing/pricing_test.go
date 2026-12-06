package pricing

import (
	"os"
	"testing"
	"time"
)

func i64(v int64) *int64 { return &v }

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func byModel(entries []Entry) map[string]Entry {
	m := map[string]Entry{}
	for _, e := range entries {
		m[e.Model] = e
	}
	return m
}

// Anthropic 价格页：显示名换算成型号 ID，退役但仍列着价格的照样读，短、长提示两行合成分档价。
func TestParseAnthropic(t *testing.T) {
	entries, _, err := parseAnthropic(readFixture(t, "anthropic_pricing.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := byModel(entries)
	opus := m["claude-opus-5-5"]
	if opus.Name != "Claude Opus 5.5" || opus.Price.Input != 4_000_000 || opus.Price.Output != 20_000_000 ||
		*opus.Price.CacheRead != 200_000 {
		t.Fatalf("opus 5.5: %+v", opus)
	}
	if s := m["claude-sonnet-5-5"].Price; s.Input != 2_000_000 || *s.CacheRead != 100_000 || *s.CacheWrite != 2_500_000 ||
		*s.CacheWrite1h != 4_000_000 {
		t.Fatalf("sonnet 5.5: %+v", s)
	}
	haiku := m["claude-haiku-5-5"].Price
	if haiku.Input != 100_000 || haiku.Tier == nil || haiku.Tier.Threshold != 100_000 || haiku.Tier.Input != 500_000 {
		t.Fatalf("haiku 5.5: %+v tier %+v", haiku, haiku.Tier)
	}
	// 标了退役、仍列着价格的照样读（说明里套着括号："retired, except on … (Google managed) and Bedrock"）
	if p := m["claude-opus-4-1"].Price; p.Input != 15_000_000 || p.Output != 75_000_000 || *p.CacheWrite1h != 30_000_000 {
		t.Fatalf("retired opus 4.1: %+v", p)
	}
	if p := m["claude-sonnet-4"].Price; p.Input != 3_000_000 || *p.CacheRead != 300_000 {
		t.Fatalf("retired sonnet 4: %+v", p)
	}
	if _, _, err := parseAnthropic([]byte("# Pricing\n\n## Other\n")); err == nil {
		t.Fatal("page without Model pricing should fail")
	}
}

// 算费用：输入扣掉缓存部分，缓存按缓存价，输出和思考按输出价；限时价按时间，分档按提示长度。
func TestCost(t *testing.T) {
	p := Price{Rates: Rates{Input: 2_000_000, Output: 12_000_000, CacheRead: i64(200_000)},
		Tier: &Tier{Threshold: 200_000, Rates: Rates{Input: 4_000_000, Output: 18_000_000, CacheRead: i64(400_000)}}}
	now := time.Now()
	u := Usage{Prompt: 1000, Cached: 400, Output: 100, Thoughts: 50}
	a := p.At(u.Prompt, now)
	// 600 × $2/M + 400 × $0.2/M + 150 × $12/M = $0.0012 + $0.00008 + $0.0018 = $0.00308
	if a.Tier || a.Nanos(u) != 3_080_000 {
		t.Fatalf("base cost: %+v %d", a, a.Nanos(u))
	}
	// 缓存写入：没有单独价格时按输入价的 1.25 倍（5 分钟）、2 倍（1 小时）。
	// 300 × $2/M + 400 × $0.2/M + 200 × $2.5/M + 100 × $4/M + 150 × $12/M
	// = $0.0006 + $0.00008 + $0.0005 + $0.0004 + $0.0018 = $0.00338
	w := Usage{Prompt: 1000, Cached: 400, CacheWrite: 300, CacheWrite1h: 100, Output: 100, Thoughts: 50}
	if got := a.Nanos(w); got != 3_380_000 {
		t.Fatalf("cache write cost: %d", got)
	}
	a.CacheWrite = i64(3_000_000)
	if got := a.Nanos(w); got != 3_480_000 {
		t.Fatalf("manual cache write price: %d", got)
	}
	if a := p.At(200_001, now); !a.Tier || a.Input != 4_000_000 {
		t.Fatalf("tier not applied: %+v", a)
	}
	if a := p.At(200_000, now); a.Tier {
		t.Fatal("tier applies only above the threshold")
	}

	promo := Price{Rates: Rates{Input: 1_500_000, Output: 7_500_000},
		Promo: &Promo{End: now.Add(time.Hour).UnixMilli(), Rates: Rates{Input: 750_000, Output: 3_750_000}}}
	if a := promo.At(10, now); !a.Promo || a.Input != 750_000 {
		t.Fatalf("promo not applied: %+v", a)
	}
	if a := promo.At(10, now.Add(2*time.Hour)); a.Promo || a.Input != 1_500_000 {
		t.Fatalf("promo after end: %+v", a)
	}
	// 没有缓存价时缓存部分按输入价：(2 + 1) × $0.3/M + 1 × $2.5/M = $0.0000034。
	r := Rates{Input: 300_000, Output: 2_500_000}
	if got := r.Nanos(Usage{Prompt: 3, Cached: 1, Output: 1}); got != 3400 {
		t.Fatalf("no cache price: %d", got)
	}
	// 四舍五入到十亿分之一美元：1 × $0.0015/M = 1.5 纳美元 → 2。
	if got := (Rates{Input: 1500}).Nanos(Usage{Prompt: 1}); got != 2 {
		t.Fatalf("rounding: %d", got)
	}
}

// 查价：模型 ID、去掉档位的家族名、别名依次查，同一个名字手动价优先。
func TestBookFind(t *testing.T) {
	b := NewBook([]Entry{
		{Model: "claude-sonnet-4-5", Source: SourceOfficial, Price: Price{Rates: Rates{Input: 3, Output: 15}}},
		{Model: "claude-haiku-4-5", Source: SourceOfficial, Price: Price{Rates: Rates{Input: 1, Output: 5}}},
		{Model: "claude-opus-5-5", Source: SourceOfficial, Price: Price{Rates: Rates{Input: 4, Output: 20}}},
		{Model: "claude-opus-5-5", Source: SourceManual, Price: Price{Rates: Rates{Input: 1, Output: 1}}},
		{Model: "gpt-oss-120b", Source: SourceManual, Price: Price{Rates: Rates{Input: 9, Output: 9}}},
	})
	cases := map[string]string{
		"claude-sonnet-4.5": "claude-sonnet-4-5/official",
		"claude-opus-5.5":   "claude-opus-5-5/manual",
		"claude-opus-5-5":   "claude-opus-5-5/manual",
		"gpt-oss-120b":      "gpt-oss-120b/manual",
		"grok-4.7":          "",
		"auto":              "",
	}
	for model, want := range cases {
		e, ok := b.Find(model)
		got := ""
		if ok {
			got = e.Model + "/" + e.Source
		}
		if got != want {
			t.Errorf("Find(%q) = %q, want %q", model, got, want)
		}
	}
	if e, ok := b.Official("claude-opus-5.5"); !ok || e.Source != SourceOfficial {
		t.Fatalf("Official: %+v %v", e, ok)
	}
}

// 按目标费用调整输入的分配：偏高时写入改读取、再普通输入改读取，偏低时读取改写入、再普通输入改写入；
// 总量不变，普通输入至少留 1；到了极限还差时 full 为假。
func TestAlign(t *testing.T) {
	// Sonnet 5.5：输入 $2、5 分钟写入 $2.5、1 小时写入 $4、读取 $0.1、输出 $10（每百万 token）。
	r := Rates{Input: 2_000_000, Output: 10_000_000, CacheRead: i64(100_000), CacheWrite: i64(2_500_000), CacheWrite1h: i64(4_000_000)}
	check := func(name string, u Usage, target int64, wantFull bool) Usage {
		t.Helper()
		out, full := r.Align(u, target)
		plain := out.Prompt - out.Cached - out.CacheWrite
		if out.Prompt != u.Prompt || out.Output != u.Output || plain < 1 || out.Cached < 0 || out.CacheWrite < out.CacheWrite1h || out.CacheWrite1h < 0 {
			t.Fatalf("%s：分配不合法 %+v", name, out)
		}
		if full != wantFull {
			t.Fatalf("%s：full = %v，费用 %d，目标 %d", name, full, r.Nanos(out), target)
		}
		if full && abs(r.Nanos(out)-target) > 2500 {
			t.Fatalf("%s：费用 %d，目标 %d", name, r.Nanos(out), target)
		}
		return out
	}
	// 模拟成全部写入（$0.2505），目标 $0.08：写入大部分改成读取。
	out := check("调低", Usage{Prompt: 100_000, CacheWrite: 100_000, Output: 50}, 80_000_000, true)
	if out.Cached < 70_000 || out.CacheWrite > 30_000 {
		t.Fatalf("调低：%+v", out)
	}
	// 几乎全部读取（$0.0129），目标 $0.02：一部分读取改成写入。
	out = check("调高", Usage{Prompt: 100_000, Cached: 99_000, CacheWrite: 1_000, Output: 50}, 20_000_000, true)
	if out.CacheWrite < 3_000 {
		t.Fatalf("调高：%+v", out)
	}
	// 没有缓存断点（全是普通输入，$0.02），目标 $0.005：普通输入改成读取。
	check("普通输入改读取", Usage{Prompt: 10_000}, 5_000_000, true)
	// 1 小时写入先改：$0.04 → $0.03。
	if out := check("1 小时写入先改", Usage{Prompt: 10_000, CacheWrite: 10_000, CacheWrite1h: 10_000}, 30_000_000, true); out.CacheWrite1h >= 10_000 {
		t.Fatalf("应先改 1 小时写入：%+v", out)
	}
	// 目标太高：全部改成写入（普通输入留 1）仍不够。
	if out := check("太高", Usage{Prompt: 1_000, Cached: 1_000}, 1_000_000_000, false); out.CacheWrite != 999 {
		t.Fatalf("太高：%+v", out)
	}
	// 目标太低：全部改成读取仍高（输出的费用改不了）。
	check("太低", Usage{Prompt: 1_000, Output: 1_000}, 0, false)
}
