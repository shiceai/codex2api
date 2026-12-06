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

// newTestService 用临时库和假价格页构造服务：Anthropic 价格页返回 page 的内容（为空时返回 500）。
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
	s.sources[0].URL = srv.URL + "/anthropic"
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

func insertUsage(t *testing.T, st *store.Store, model string, prompt, output int64) int64 {
	t.Helper()
	cached, thoughts := int64(0), int64(0)
	rec := &store.UsageRecord{RequestID: "r-" + model, ResolvedModel: model, PromptTokens: prompt, OutputTokens: output,
		CachedTokens: &cached, ThoughtsTokens: &thoughts, TotalTokens: prompt + output, StatusCode: 200}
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

// 同步：读不到价格页时记失败；读到后补算之前没价格的用量记录，没有价格的保持未算；页面改版只读出很少的型号时
// 保留原价格。已不再同步的来源的官方价留在库里，不读。
func TestSyncAndBackfill(t *testing.T) {
	ctx := context.Background()
	page := pageValue(nil)
	s, st := newTestService(t, page)
	raw, _ := json.Marshal(Price{Rates: Rates{Input: 1, Output: 1}})
	old := store.ModelPrice{Model: "retired-model", Source: SourceOfficial, Vendor: "retired-vendor", PriceJSON: string(raw), UpdatedAt: 1}
	if err := st.UpsertModelPrices(ctx, []store.ModelPrice{old}); err != nil {
		t.Fatal(err)
	}

	opusID := insertUsage(t, st, "claude-opus-5.5", 1000, 100)
	ossID := insertUsage(t, st, "gpt-oss-120b", 1000, 100)

	status, err := s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Sources) != 1 || status.Sources[0].OK || !strings.Contains(status.Sources[0].Error, "500") {
		t.Fatalf("status: %+v", status)
	}
	if nanos, _ := usageCost(t, st, opusID); nanos != nil {
		t.Fatalf("no price yet, got cost %d", *nanos)
	}

	page.Store(readFixture(t, "anthropic_pricing.md"))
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
	// 1000 × $4/M + 100 × $20/M = $0.006
	nanos, cost := usageCost(t, st, opusID)
	if nanos == nil || *nanos != 6_000_000 || cost == nil || cost.Model != "claude-opus-5-5" || !cost.Backfilled || cost.Input != 4_000_000 {
		t.Fatalf("opus backfill: %v %+v", nanos, cost)
	}
	if nanos, _ := usageCost(t, st, ossID); nanos != nil {
		t.Fatalf("unpriced model got cost %d", *nanos)
	}
	if _, ok := s.Book().Find("retired-model"); ok {
		t.Fatal("price from a dropped source should not load")
	}

	full := string(readFixture(t, "anthropic_pricing.md"))
	page.Store([]byte(full[:strings.Index(full, "| Claude Opus 5 |")]))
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

// 手动设价：优先于官方价，补算没价格的记录，已算过的不变；删除手动价恢复官方价。
func TestManualPrice(t *testing.T) {
	ctx := context.Background()
	s, st := newTestService(t, pageValue(readFixture(t, "anthropic_pricing.md")))
	if _, err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	ossID := insertUsage(t, st, "gpt-oss-120b", 2000, 1000)
	// 联网搜索的记录：补算时按详情里的次数加上搜索费。
	searchRec := &store.UsageRecord{RequestID: "r-search", ResolvedModel: "gpt-oss-120b", PromptTokens: 2000, OutputTokens: 1000,
		TotalTokens: 3000, StatusCode: 200, Detail: json.RawMessage(`{"web_search":{"query":"q","requests":1,"results":10}}`)}
	if err := st.InsertUsage(ctx, searchRec); err != nil {
		t.Fatal(err)
	}
	logs, _, _ := st.UsageLogs(ctx, store.UsageFilter{RequestID: "r-search"}, 1, 0)

	if err := s.SetManual(ctx, "gpt-oss-120b", Price{Rates: Rates{Input: 100_000, Output: 500_000}}); err != nil {
		t.Fatal(err)
	}
	// 2000 × $0.1/M + 1000 × $0.5/M = $0.0007
	if nanos, cost := usageCost(t, st, ossID); nanos == nil || *nanos != 700_000 || cost.Source != SourceManual || cost.WebSearches != 0 {
		t.Fatalf("manual backfill: %v %+v", nanos, cost)
	}
	// 再加一次搜索费 $0.01。
	if nanos, cost := usageCost(t, st, logs[0].ID); nanos == nil || *nanos != 10_700_000 || cost.WebSearches != 1 || cost.WebSearch != WebSearchPrice {
		t.Fatalf("search backfill: %v %+v", nanos, cost)
	}
	// 手动价优先于官方价。
	if err := s.SetManual(ctx, "claude-opus-5-5", Price{Rates: Rates{Input: 1, Output: 1}}); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Book().Find("claude-opus-5-5"); e.Source != SourceManual {
		t.Fatalf("manual should win: %+v", e)
	}
	if err := s.DeleteManual(ctx, "claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Book().Find("claude-opus-5-5"); e.Source != SourceOfficial {
		t.Fatalf("official after delete: %+v", e)
	}
	// 改价不影响已算过的记录。
	if err := s.SetManual(ctx, "gpt-oss-120b", Price{Rates: Rates{Input: 900_000, Output: 900_000}}); err != nil {
		t.Fatal(err)
	}
	if nanos, _ := usageCost(t, st, ossID); *nanos != 700_000 {
		t.Fatalf("priced record changed: %d", *nanos)
	}

	if err := s.SetManual(ctx, "bad name!", Price{Rates: Rates{Input: 1, Output: 1}}); err != ErrInvalidModel {
		t.Fatalf("invalid model: %v", err)
	}
	if err := s.SetManual(ctx, "x", Price{}); err != ErrInvalidPrice {
		t.Fatalf("invalid price: %v", err)
	}
	if err := s.DeleteManual(ctx, "not-set"); err != store.ErrNotFound {
		t.Fatalf("delete missing: %v", err)
	}
}
