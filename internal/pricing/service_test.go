package pricing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shiceai/codex2api/internal/store"
)

// newTestService 用临时库和假价格页构造服务：OpenAI 价格页返回 page 的内容（为空时返回 500）。
func newTestService(t *testing.T, page *atomic.Value) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, _ := page.Load().([]byte)
		if len(body) == 0 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	s := New(st)
	s.sources[0].URL = srv.URL + "/pricing.md"
	if err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func pageValue(data []byte) *atomic.Value {
	v := &atomic.Value{}
	v.Store(data)
	return v
}

func insertUsage(t *testing.T, st *store.Store, model, tier string, prompt, output int64) int64 {
	t.Helper()
	cached, thoughts := int64(0), int64(0)
	rec := &store.UsageRecord{RequestID: "r-" + model + "-" + tier, ResolvedModel: model, ServiceTier: tier, PromptTokens: prompt,
		OutputTokens: output, CachedTokens: &cached, ThoughtsTokens: &thoughts, TotalTokens: prompt + output, StatusCode: 200,
		WebSearchCalls: 2}
	if err := st.InsertUsage(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	logs, _, err := st.UsageLogs(context.Background(), store.UsageFilter{RequestID: rec.RequestID}, 1, 0)
	if err != nil || len(logs) != 1 {
		t.Fatalf("usage logs: %v %d", err, len(logs))
	}
	return logs[0].ID
}

func usageCost(t *testing.T, st *store.Store, id int64) (*int64, *store.UsageCost) {
	t.Helper()
	l, err := st.UsageLogByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var d store.UsageDetail
	if len(l.Detail) > 0 {
		if err := json.Unmarshal(l.Detail, &d); err != nil {
			t.Fatal(err)
		}
	}
	return l.CostNanos, d.Cost
}

// 同步：读不到价格页时记失败；读到后按记录的服务档位补算之前没价格的用量记录（含网页搜索费），没有价格或档位
// 认不出的保持未算；页面改版只读出很少的型号时保留原价格。已不再同步的来源的官方价留在库里，不读。
func TestSyncAndBackfill(t *testing.T) {
	ctx := context.Background()
	page := pageValue(nil)
	s, st := newTestService(t, page)
	raw, _ := json.Marshal(Price{Standard: &Band{Rates: Rates{Input: 1, Output: 1}}})
	old := store.ModelPrice{Model: "retired-model", Source: SourceOfficial, Vendor: "retired-vendor", PriceJSON: string(raw), UpdatedAt: 1}
	if err := st.UpsertModelPrices(ctx, []store.ModelPrice{old}); err != nil {
		t.Fatal(err)
	}

	lunaID := insertUsage(t, st, "gpt-6-luna", "", 1000, 100)
	fastID := insertUsage(t, st, "gpt-6-luna", "priority", 1000, 100)
	scaleID := insertUsage(t, st, "gpt-6-luna", "scale", 1000, 100)
	ossID := insertUsage(t, st, "gpt-oss-120b", "", 1000, 100)

	status, err := s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Sources) != 1 || status.Sources[0].OK || !strings.Contains(status.Sources[0].Error, "500") {
		t.Fatalf("status: %+v", status)
	}
	if nanos, _ := usageCost(t, st, lunaID); nanos != nil {
		t.Fatalf("no price yet, got cost %d", *nanos)
	}

	page.Store(readFixture(t, "openai_pricing.md"))
	status, err = s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Sources[0].OK || status.Sources[0].Prices < 10 {
		t.Fatalf("second status: %+v", status)
	}
	if saved, _ := s.Status(ctx); saved.AttemptAt != status.AttemptAt {
		t.Fatalf("status not saved: %+v", saved)
	}
	// 1000 × $0.1/M + 100 × $0.5/M + 2 次搜索 × $0.01 = $0.00015 + $0.02
	nanos, cost := usageCost(t, st, lunaID)
	if nanos == nil || *nanos != 20_150_000 || cost == nil || cost.Model != "gpt-6-luna" || !cost.Backfilled || cost.Input != 100_000 ||
		cost.Band != "" || cost.WebSearch != 10_000 {
		t.Fatalf("luna backfill: %v %+v", nanos, cost)
	}
	// Fast 档：1000 × $0.2/M + 100 × $1/M + $0.02
	if nanos, cost := usageCost(t, st, fastID); nanos == nil || *nanos != 20_300_000 || cost.Band != BandFast || cost.Input != 200_000 {
		t.Fatalf("fast backfill: %v %+v", nanos, cost)
	}
	for _, id := range []int64{scaleID, ossID} {
		if nanos, _ := usageCost(t, st, id); nanos != nil {
			t.Fatalf("unpriced record %d got cost %d", id, *nanos)
		}
	}
	if _, ok := s.Book().Quote("retired-model", ""); ok {
		t.Fatal("price from a dropped source should not load")
	}

	full := string(readFixture(t, "openai_pricing.md"))
	page.Store([]byte(full[:strings.Index(full, "| gpt-6-sol |")] + "\n\nShort context: ≤272K input tokens.\n"))
	n := len(s.Book().official)
	status, err = s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Sources[0].OK || !strings.Contains(status.Sources[0].Error, "八成") || status.Sources[0].SuccessAt == 0 {
		t.Fatalf("third status: %+v", status)
	}
	if len(s.Book().official) != n {
		t.Fatalf("prices should be kept: %d → %d", n, len(s.Book().official))
	}
}

// 手动设价：设了的档位优先于官方价，没设的档位用官方价，补算没价格的记录，已算过的不变；删除手动价恢复官方价。
func TestManualPrice(t *testing.T) {
	ctx := context.Background()
	s, st := newTestService(t, pageValue(readFixture(t, "openai_pricing.md")))
	if _, err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	ossID := insertUsage(t, st, "gpt-oss-120b", "", 2000, 1000)

	band := func(in, out int64) *Band { return &Band{Rates: Rates{Input: in, Output: out}} }
	if err := s.SetManual(ctx, "gpt-oss-120b", Price{Standard: band(100_000, 500_000)}); err != nil {
		t.Fatal(err)
	}
	// 2000 × $0.1/M + 1000 × $0.5/M = $0.0007，网页搜索按官方的单价另算 $0.02。
	if nanos, cost := usageCost(t, st, ossID); nanos == nil || *nanos != 20_700_000 || cost.Source != SourceManual {
		t.Fatalf("manual backfill: %v %+v", nanos, cost)
	}
	// 手动价设了的档位优先于官方价，没设的档位用官方价。
	if err := s.SetManual(ctx, "gpt-6-luna", Price{Fast: band(1, 1)}); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.Book().Quote("gpt-6-luna", "priority"); q.Source != SourceManual {
		t.Fatalf("manual should win: %+v", q)
	}
	if q, _ := s.Book().Quote("gpt-6-luna", ""); q.Source != SourceOfficial {
		t.Fatalf("official for bands not set: %+v", q)
	}
	if err := s.DeleteManual(ctx, "gpt-6-luna"); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.Book().Quote("gpt-6-luna", "priority"); q.Source != SourceOfficial {
		t.Fatalf("official after delete: %+v", q)
	}
	// 改价不影响已算过的记录。
	if err := s.SetManual(ctx, "gpt-oss-120b", Price{Standard: band(900_000, 900_000)}); err != nil {
		t.Fatal(err)
	}
	if nanos, _ := usageCost(t, st, ossID); *nanos != 20_700_000 {
		t.Fatalf("priced record changed: %d", *nanos)
	}

	if err := s.SetManual(ctx, "bad name!", Price{Standard: band(1, 1)}); err != ErrInvalidModel {
		t.Fatalf("invalid model: %v", err)
	}
	if err := s.SetManual(ctx, "x", Price{}); err != ErrInvalidPrice {
		t.Fatalf("invalid price: %v", err)
	}
	if err := s.DeleteManual(ctx, "not-set"); err != store.ErrNotFound {
		t.Fatalf("delete missing: %v", err)
	}
}

// 按别的模型计价：用那个模型的价格补算，费用里的型号和来源是那个模型的；参照的模型要有价格、不能是自己、不能也按
// 别的模型计价，被参照的模型不能再按别的模型计价。
func TestManualRef(t *testing.T) {
	ctx := context.Background()
	s, st := newTestService(t, pageValue(readFixture(t, "openai_pricing.md")))
	if _, err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	id := insertUsage(t, st, "codex-auto-review", "", 2000, 1000)
	if nanos, _ := usageCost(t, st, id); nanos != nil {
		t.Fatalf("priced without a price: %d", *nanos)
	}
	if err := s.SetManual(ctx, "codex-auto-review", Price{Ref: "gpt-6-luna"}); err != nil {
		t.Fatal(err)
	}
	// 按 gpt-6-luna 的官方价：2000 × $0.1/M + 1000 × $0.5/M = $0.0007，网页搜索 2 次 $0.02。
	if nanos, cost := usageCost(t, st, id); nanos == nil || *nanos != 20_700_000 || cost.Model != "gpt-6-luna" ||
		cost.Source != SourceOfficial {
		t.Fatalf("ref backfill: %v %+v", nanos, cost)
	}
	cases := []struct {
		model, ref string
		want       error
	}{
		{"codex-auto-review", "codex-auto-review", ErrInvalidRef},
		{"x", "gpt-unknown", ErrInvalidRef},
		{"x", "codex-auto-review", ErrInvalidRef},
		{"x", "bad name!", ErrInvalidRef},
		{"gpt-6-luna", "gpt-5.6-luna", ErrReferenced},
	}
	for _, c := range cases {
		if err := s.SetManual(ctx, c.model, Price{Ref: c.ref}); err != c.want {
			t.Errorf("SetManual(%q, ref %q) = %v, want %v", c.model, c.ref, err, c.want)
		}
	}
	if err := s.SetManual(ctx, "x", Price{Ref: "gpt-6-luna", Standard: &Band{Rates: Rates{Input: 1, Output: 1}}}); err != ErrInvalidPrice {
		t.Fatalf("ref with bands: %v", err)
	}
}
