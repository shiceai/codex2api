package pricing

import (
	"os"
	"slices"
	"strings"
	"testing"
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

func eq(p *int64, v int64) bool { return p != nil && *p == v }

// OpenAI 价格页：各档位的短、长上下文价，30 分钟、12 小时写入价；老型号的三列表；Batch 一节里小标题下的 Flex 表；
// 促销价优先于原价；专用模型的长短上下文两行合成一个；图片模型读标准档的文字、图片两组单价；没有 token 价格的（嵌入、审核）、实时语音模型、别的表
// （音频）不读；联网搜索价附在每个型号上。
func TestParseOpenAI(t *testing.T) {
	entries, skipped, err := parseOpenAI(readFixture(t, "openai_pricing.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped: %+v", skipped)
	}
	m := byModel(entries)
	luna := m["gpt-6-luna"].Price
	s := luna.Standard
	if s == nil || s.Input != 100_000 || s.Output != 500_000 || !eq(s.CacheRead, 10_000) ||
		!eq(s.CacheWrite, 125_000) || !eq(s.CacheWriteLong, 250_000) {
		t.Fatalf("gpt-6-luna standard: %+v", s)
	}
	if l := s.Long; l == nil || l.Threshold != 272_000 || l.Input != 200_000 || l.Output != 750_000 || !eq(l.CacheWriteLong, 500_000) {
		t.Fatalf("gpt-6-luna long: %+v", s.Long)
	}
	if luna.Flex == nil || luna.Flex.Input != 50_000 || luna.Fast == nil || luna.Fast.Input != 200_000 ||
		luna.Fast.Long == nil || luna.Fast.Long.Output != 1_500_000 || luna.Ultrafast != nil {
		t.Fatalf("gpt-6-luna bands: flex %+v fast %+v ultrafast %+v", luna.Flex, luna.Fast, luna.Ultrafast)
	}
	if !eq(luna.WebSearch, 10_000) {
		t.Fatalf("web search: %v", luna.WebSearch)
	}
	if terra := m["gpt-5.6-terra"].Price; terra.Standard.Input != 2_000_000 || terra.Standard.Long.Output != 18_000_000 {
		t.Fatalf("gpt-5.6-terra: %+v", terra.Standard)
	}
	// 写入价是"-"：没有单独的写入价；Fast 没有长上下文价。
	if p := m["gpt-5.5"].Price; p.Standard.Input != 5_000_000 || p.Standard.CacheWrite != nil || p.Standard.Long == nil ||
		p.Fast == nil || p.Fast.Input != 12_500_000 || p.Fast.Long != nil {
		t.Fatalf("gpt-5.5: %+v fast %+v", p.Standard, p.Fast)
	}
	if p := m["gpt-5.5-pro"].Price; p.Standard.CacheRead != nil || p.Standard.Output != 180_000_000 {
		t.Fatalf("gpt-5.5-pro: %+v", p.Standard)
	}
	if p := m["gpt-5.4-mini"].Price; p.Standard.Input != 750_000 || !eq(p.Standard.CacheRead, 75_000) || p.Standard.Long != nil ||
		p.Fast == nil || p.Fast.Input != 1_500_000 {
		t.Fatalf("gpt-5.4-mini: %+v", p)
	}
	if p := m["gpt-6.2-sol"].Price; p.Ultrafast == nil || p.Ultrafast.Input != 6_000_000 {
		t.Fatalf("gpt-6.2-sol ultrafast should use the promotion: %+v", p.Ultrafast)
	}
	if p := m["gpt-6.1-sol"].Price; p.Ultrafast == nil || p.Ultrafast.Input != 12_000_000 {
		t.Fatalf("gpt-6.1-sol ultrafast: %+v", p.Ultrafast)
	}
	if p := m["gpt-6-cyber"].Price; p.Standard == nil || p.Standard.Input != 20_000_000 || p.Standard.Long == nil ||
		p.Standard.Long.Input != 40_000_000 || p.Standard.Long.Threshold != 272_000 {
		t.Fatalf("gpt-6-cyber: %+v", p.Standard)
	}
	if p := m["gpt-5.6-cyber"].Price; p.Standard == nil || !eq(p.Standard.CacheWrite, 15_625_000) || p.Standard.Long != nil {
		t.Fatalf("gpt-5.6-cyber: %+v", p.Standard)
	}
	if p := m["gpt-5.3-codex"].Price; p.Standard.Input != 1_750_000 || p.Fast == nil || p.Fast.Input != 3_500_000 {
		t.Fatalf("gpt-5.3-codex: %+v", p)
	}
	// 图片模型：Text 行是标准档（没有输出价），Image 行是图片单价；Batch 表（半价）不读。
	if p := m["gpt-image-2"].Price; p.Standard == nil || p.Standard.Input != 5_000_000 || p.Standard.Output != 0 ||
		!eq(p.Standard.CacheRead, 1_250_000) || p.Image == nil || p.Image.Input != 8_000_000 || p.Image.Output != 30_000_000 ||
		!eq(p.Image.CacheRead, 2_000_000) || p.Flex != nil {
		t.Fatalf("gpt-image-2: %+v image %+v", p.Standard, p.Image)
	}
	if p := m["gpt-image-2.6-flare"].Price; p.Image == nil || p.Image.Output != 30_000_000 {
		t.Fatalf("gpt-image-2.6-flare: %+v", p.Image)
	}
	for _, model := range []string{"text-embedding-3-small", "omni-moderation-latest", "gpt-realtime", "gpt-realtime-2", "gpt-audio"} {
		if _, ok := m[model]; ok {
			t.Errorf("%s should not be read", model)
		}
	}

	full := string(readFixture(t, "openai_pricing.md"))
	if _, _, err := parseOpenAI([]byte(strings.Replace(full, "### Standard pricing data", "### Other", 1))); err == nil {
		t.Fatal("page without the standard table should fail")
	}
	const sentence = "Use **Short** for up to 272,000 input tokens."
	if _, _, err := parseOpenAI([]byte(strings.ReplaceAll(full, sentence, ""))); err == nil {
		t.Fatal("page without the long context threshold should fail")
	}
	// 促销价表优先于同档位的其他表，原价（list）表不读。
	promo := full + "\n### Ultrafast promotion pricing data\n\n| Model | Input | Output | Cached input |\n| --- | --- | --- | --- |\n" +
		"| gpt-6.2-sol | $5.00 | $25.00 | $0.25 |\n"
	entries, _, err = parseOpenAI([]byte(promo))
	if pm := byModel(entries); err != nil || pm["gpt-6.2-sol"].Price.Ultrafast == nil || pm["gpt-6.2-sol"].Price.Ultrafast.Input != 5_000_000 ||
		pm["gpt-6.1-sol"].Price.Ultrafast == nil || pm["gpt-6.1-sol"].Price.Ultrafast.Input != 12_000_000 {
		t.Fatalf("promotion: %v %+v", err, pm["gpt-6.2-sol"].Price.Ultrafast)
	}
	entries, _, err = parseOpenAI([]byte(strings.Replace(full, "### Ultrafast pricing data", "### Ultrafast list pricing data", 1)))
	if p := byModel(entries)["gpt-6.1-sol"].Price; err != nil || p.Ultrafast != nil {
		t.Fatalf("list: %v %+v", err, p.Ultrafast)
	}
	// 新的阈值写法（2026-12-18 起）。
	entries, _, err = parseOpenAI([]byte(strings.ReplaceAll(full, sentence,
		"For models and service tiers with **Long** rates, use **Short** for requests with up to 300,000 input tokens, including cached input.")))
	if p := byModel(entries)["gpt-6-luna"].Price; err != nil || p.Standard == nil || p.Standard.Long == nil || p.Standard.Long.Threshold != 300_000 {
		t.Fatalf("new threshold: %v %+v", err, p.Standard)
	}
	// 早先的阈值写法。
	entries, _, err = parseOpenAI([]byte(strings.ReplaceAll(full, sentence, "Short context: ≤256K input tokens.")))
	if p := byModel(entries)["gpt-6-luna"].Price; err != nil || p.Standard == nil || p.Standard.Long == nil || p.Standard.Long.Threshold != 256_000 {
		t.Fatalf("old threshold: %v %+v", err, p.Standard)
	}
	// 认不出的型号说明：这个型号跳过并说明原因。
	odd := strings.Replace(full, "| gpt-6-luna | $0.10 |", "| gpt-6-luna (preview) | $0.10 |", 1)
	if entries, skipped, err := parseOpenAI([]byte(odd)); err != nil || len(skipped) != 1 || skipped[0].Model != "gpt-6-luna" ||
		len(entries) != len(m)-1 {
		t.Fatalf("odd label: %v %+v %d", err, skipped, len(entries))
	}
}

// 计价档位：没写、auto、default、standard 是标准，priority 和 fast 是 Fast；认不出的不计价。
func TestBandOf(t *testing.T) {
	cases := map[string]string{"": BandStandard, "auto": BandStandard, "default": BandStandard, "Standard": BandStandard,
		"flex": BandFlex, "priority": BandFast, "fast": BandFast, "ultrafast": BandUltrafast, "scale": ""}
	for tier, want := range cases {
		got, ok := BandOf(tier)
		if got != want || ok != (want != "") {
			t.Errorf("BandOf(%q) = %q, %v", tier, got, ok)
		}
	}
}

// 算费用：输入扣掉缓存部分，缓存读取按读取价，写入按 30 分钟、12 小时两档的写入价，输出和思考按输出价；
// 长上下文按输入总数；没有单独的缓存价时按输入价。
func TestCost(t *testing.T) {
	b := Band{Rates: Rates{Input: 2_000_000, Output: 12_000_000, CacheRead: i64(200_000), CacheWrite: i64(2_500_000),
		CacheWriteLong: i64(5_000_000)},
		Long: &Long{Threshold: 272_000, Rates: Rates{Input: 4_000_000, Output: 18_000_000, CacheRead: i64(400_000)}}}
	u := Usage{Prompt: 1000, Cached: 400, Output: 100, Thoughts: 50}
	a := b.At(u.Prompt)
	// 600 × $2/M + 400 × $0.2/M + 150 × $12/M = $0.0012 + $0.00008 + $0.0018 = $0.00308
	if a.Long || a.Nanos(u) != 3_080_000 {
		t.Fatalf("base cost: %+v %d", a, a.Nanos(u))
	}
	// 写入 300，其中 100 是 12 小时档：
	// 300 × $2/M + 400 × $0.2/M + 200 × $2.5/M + 100 × $5/M + 150 × $12/M = $0.00348
	w := Usage{Prompt: 1000, Cached: 400, CacheWrite: 300, CacheWriteLong: 100, Output: 100, Thoughts: 50}
	if got := a.Nanos(w); got != 3_480_000 {
		t.Fatalf("cache write cost: %d", got)
	}
	if a := b.At(272_001); !a.Long || a.Input != 4_000_000 {
		t.Fatalf("long context not applied: %+v", a)
	}
	if a := b.At(272_000); a.Long {
		t.Fatal("long context applies only above the threshold")
	}
	// 没有缓存价时缓存部分按输入价：(2 + 1 + 1) × $0.3/M + 1 × $2.5/M = $0.0000037。
	r := Rates{Input: 300_000, Output: 2_500_000}
	if got := r.Nanos(Usage{Prompt: 4, Cached: 1, CacheWrite: 1, CacheWriteLong: 1, Output: 1}); got != 3700 {
		t.Fatalf("no cache price: %d", got)
	}
	// 四舍五入到十亿分之一美元：1 × $0.0015/M = 1.5 纳美元 → 2。
	if got := (Rates{Input: 1500}).Nanos(Usage{Prompt: 1}); got != 2 {
		t.Fatalf("rounding: %d", got)
	}
}

// 图片模型：文字输入按档位价，图片输入和输出按图片价；读缓存的部分先算在文字上。
func TestImageCost(t *testing.T) {
	book := NewBook([]Entry{{Model: "gpt-image-2", Source: SourceOfficial, Price: Price{
		Standard: &Band{Rates: Rates{Input: 5_000_000, CacheRead: i64(1_250_000)}},
		Image:    &Rates{Input: 8_000_000, Output: 30_000_000, CacheRead: i64(2_000_000)},
	}}})
	// 文字 20（缓存 8）、图片 100、输出 1056：12 × $5/M + 8 × $1.25/M + 100 × $8/M + 1056 × $30/M = $0.03255
	c := costOf(book, "gpt-image-2", "", Usage{Prompt: 120, Cached: 8, Image: 100, Output: 1056})
	if c == nil || c.Nanos != 32_550_000 || c.Input != 5_000_000 || c.ImageInput != 8_000_000 ||
		c.ImageCacheRead != 2_000_000 || c.Output != 30_000_000 {
		t.Fatalf("image cost: %+v", c)
	}
	// 缓存比文字多时多出来的算图片缓存：文字 10 全缓存、图片 90 里 5 缓存。
	// 10 × $1.25/M + 85 × $8/M + 5 × $2/M = $0.0007025
	if c := costOf(book, "gpt-image-2", "", Usage{Prompt: 100, Cached: 15, Image: 90}); c == nil || c.Nanos != 702_500 {
		t.Fatalf("image cache split: %+v", c)
	}
	// 手动价只改文字的单价，图片仍按官方价。
	book = NewBook([]Entry{
		{Model: "gpt-image-2", Source: SourceManual, Price: Price{Standard: &Band{Rates: Rates{Input: 1_000_000}}}},
		{Model: "gpt-image-2", Source: SourceOfficial, Price: Price{Standard: &Band{Rates: Rates{Input: 5_000_000}},
			Image: &Rates{Input: 8_000_000, Output: 30_000_000}}},
	})
	if c := costOf(book, "gpt-image-2", "", Usage{Prompt: 20, Image: 10, Output: 100}); c == nil || c.Source != SourceManual ||
		c.Input != 1_000_000 || c.ImageInput != 8_000_000 || c.Nanos != 10_000+80_000+3_000_000 {
		t.Fatalf("manual text price: %+v", c)
	}
}

// 图片模型是有图片单价的官方价型号：列出时按名字排序，带日期的快照也算，手动价和文字模型不算。
func TestImageModels(t *testing.T) {
	img := &Rates{Input: 8_000_000, Output: 30_000_000}
	book := NewBook([]Entry{
		{Model: "gpt-image-2.5-flare", Source: SourceOfficial, Price: Price{Image: img}},
		{Model: "gpt-image-2", Source: SourceOfficial, Price: Price{Image: img}},
		{Model: "gpt-5.6-luna", Source: SourceOfficial, Price: Price{Standard: &Band{Rates: Rates{Input: 1}}}},
		{Model: "mine", Source: SourceManual, Price: Price{Standard: &Band{Rates: Rates{Input: 1}}}},
	})
	if got := book.ImageModels(); !slices.Equal(got, []string{"gpt-image-2", "gpt-image-2.5-flare"}) {
		t.Fatalf("image models = %v", got)
	}
	for model, want := range map[string]bool{"gpt-image-2": true, "gpt-image-2-2026-04-21": true, "gpt-5.6-luna": false, "mine": false, "x": false} {
		if book.IsImageModel(model) != want {
			t.Errorf("IsImageModel(%q) != %v", model, want)
		}
	}
	var none *Book
	if none.ImageModels() != nil || none.IsImageModel("gpt-image-2") {
		t.Fatal("没有价格表时没有图片模型")
	}
}

// 查价：模型 ID、去掉快照日期的型号、别名依次查；同一个名字每个档位手动价优先，手动价没设的档位用官方价；
// 档位认不出或没有这一档时不计价。
func TestBookQuote(t *testing.T) {
	std := func(in int64) *Band { return &Band{Rates: Rates{Input: in, Output: in}} }
	b := NewBook([]Entry{
		{Model: "gpt-6-luna", Source: SourceOfficial, Price: Price{Standard: std(1), Fast: std(2), WebSearch: i64(10_000)}},
		{Model: "gpt-6-luna", Source: SourceManual, Price: Price{Fast: std(9)}},
		{Model: "gpt-5.6-sol", Source: SourceOfficial, Price: Price{Standard: std(5)}},
		{Model: "gpt-reserve", Source: SourceManual, Price: Price{Standard: std(7)}},
		{Model: "codex-auto-review", Source: SourceManual, Price: Price{Ref: "gpt-6-luna"}},
		{Model: "gpt-5.5", Source: SourceManual, Price: Price{Ref: "gpt-reserve"}},
		{Model: "chain", Source: SourceManual, Price: Price{Ref: "codex-auto-review"}},
		{Model: "dangling", Source: SourceManual, Price: Price{Ref: "nothing"}},
	})
	cases := []struct{ model, tier, want string }{
		{"gpt-6-luna", "", "gpt-6-luna/official/standard/1"},
		{"gpt-6-luna", "priority", "gpt-6-luna/manual/fast/9"},
		{"gpt-6-luna", "flex", ""},
		{"gpt-6-luna", "scale", ""},
		{"gpt-6-luna-2026-11-01", "auto", "gpt-6-luna/official/standard/1"},
		{"gpt-daybreak-blue-latest", "", "gpt-5.6-sol/official/standard/5"},
		{"gpt-reserve", "default", "gpt-reserve/manual/standard/7"},
		{"gpt-reserve", "fast", ""},
		// 按别的模型计价：用那个模型的价格（手动价覆盖官方价、没有的档位不计价），型号和来源是那个模型的。
		{"codex-auto-review", "", "gpt-6-luna/official/standard/1"},
		{"codex-auto-review", "priority", "gpt-6-luna/manual/fast/9"},
		{"codex-auto-review", "flex", ""},
		{"gpt-5.5", "", "gpt-reserve/manual/standard/7"},
		{"gpt-5.5-2026-04-23", "default", "gpt-reserve/manual/standard/7"},
		// 只跟一层：参照的模型自己也按别的模型计价、或没有价格时不计价。
		{"chain", "", ""},
		{"dangling", "", ""},
	}
	for _, c := range cases {
		q, ok := b.Quote(c.model, c.tier)
		got := ""
		if ok {
			got = q.Model + "/" + q.Source + "/" + q.Band + "/" + string(rune('0'+q.Rates.Input))
			if q.WebSearch != 10_000 {
				t.Errorf("Quote(%q) web search = %d", c.model, q.WebSearch)
			}
		}
		if got != c.want {
			t.Errorf("Quote(%q, %q) = %q, want %q", c.model, c.tier, got, c.want)
		}
	}
	if e, ok := b.Official("gpt-6-luna"); !ok || e.Source != SourceOfficial {
		t.Fatalf("Official: %+v %v", e, ok)
	}
	if _, ok := b.Manual("gpt-6-luna-2026-11-01"); ok {
		t.Fatal("Manual looks up the name only")
	}
	// Effective：各档位生效的价格加联网搜索价，按别的模型计价的和没有价格的不能当参照。
	if p, ok := b.Effective("gpt-6-luna"); !ok || p.Standard.Input != 1 || p.Fast.Input != 9 || p.Flex != nil ||
		p.WebSearch == nil || *p.WebSearch != 10_000 {
		t.Fatalf("Effective(gpt-6-luna) = %+v %v", p, ok)
	}
	for _, m := range []string{"codex-auto-review", "gpt-5.5", "nothing", ""} {
		if _, ok := b.Effective(m); ok {
			t.Errorf("Effective(%q) should be unpriced", m)
		}
	}
	if got := b.Referrers("codex-auto-review"); len(got) != 1 || got[0] != "chain" {
		t.Errorf("Referrers = %v", got)
	}
}

// 价格校验：至少一个档位，各档位单价可用，长上下文阈值为正。
func TestPriceValid(t *testing.T) {
	ok := &Band{Rates: Rates{Input: 1, Output: 1}}
	cases := []struct {
		p    Price
		want bool
	}{
		{Price{}, false},
		{Price{Fast: ok}, true},
		{Price{Standard: &Band{Rates: Rates{Input: -1, Output: 1}}}, false},
		{Price{Standard: &Band{Rates: Rates{}}}, false},
		{Price{Standard: &Band{Rates: Rates{Input: 1, CacheWriteLong: i64(-1)}}}, false},
		{Price{Standard: &Band{Rates: ok.Rates, Long: &Long{Threshold: 0, Rates: ok.Rates}}}, false},
		{Price{Standard: &Band{Rates: ok.Rates, Long: &Long{Threshold: 1, Rates: ok.Rates}}}, true},
		{Price{Standard: ok, WebSearch: i64(-1)}, false},
		{Price{Ref: "gpt-6-luna"}, true},
		{Price{Ref: "gpt-6-luna", Standard: ok}, false},
		{Price{Ref: "gpt-6-luna", WebSearch: i64(1)}, false},
	}
	for i, c := range cases {
		if got := c.p.Valid(); got != c.want {
			t.Errorf("case %d: Valid() = %v, want %v", i, got, c.want)
		}
	}
}
