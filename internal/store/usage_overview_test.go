package store

import (
	"context"
	"reflect"
	"strconv"
	"testing"
)

func i64(v int64) *int64 { return &v }

// 总计 = 归档的 + 还在的：清理前后一样，分几批清理也一样；起点是最早一条记录的时间。
func TestUsageTotalsSurvivePurge(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if tot, err := s.UsageTotals(ctx); err != nil || tot != (UsageTotals{}) {
		t.Fatalf("empty totals: %+v %v", tot, err)
	}
	recs := []*UsageRecord{
		// 管理端发起的（账号检测、降智检测）不算，第一批清理的只有它们。
		{RequestID: "quiz", APIKeyID: -1, StatusCode: 200, PromptTokens: 900, TotalTokens: 2000, CostNanos: i64(9), CreatedAt: 900},
		{RequestID: "probe", APIKeyID: 0, StatusCode: 500, CreatedAt: 1200},
		{RequestID: "a", StatusCode: 200, PromptTokens: 100, OutputTokens: 10, CachedTokens: i64(60), TotalTokens: 110, CostNanos: i64(500), CreatedAt: 1000},
		{RequestID: "b", StatusCode: 429, CreatedAt: 1500},
		{RequestID: "c", StatusCode: 200, PromptTokens: 20, OutputTokens: 5, TotalTokens: 25, CreatedAt: 1800}, // 没有价格
		{RequestID: "d", StatusCode: 200, PromptTokens: 7, OutputTokens: 3, CachedTokens: i64(1), TotalTokens: 10, CostNanos: i64(40), CreatedAt: 5000},
	}
	for _, r := range recs {
		if r.RequestID != "quiz" && r.RequestID != "probe" {
			r.APIKeyID = 1
		}
	}
	if err := s.InsertUsage(ctx, recs...); err != nil {
		t.Fatal(err)
	}
	want := UsageTotals{UsageSummary: UsageSummary{Requests: 4, Successes: 3, PromptTokens: 127, OutputTokens: 18,
		CachedTokens: 61, TotalTokens: 145, CostNanos: 540, Unpriced: 1}, Since: 1000}
	if tot, err := s.UsageTotals(ctx); err != nil || tot != want {
		t.Fatalf("totals before purge = %+v %v", tot, err)
	}
	for {
		n, err := s.PurgeUsageBatch(ctx, 2000, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if tot, err := s.UsageTotals(ctx); err != nil || tot != want {
		t.Fatalf("totals after purge = %+v %v", tot, err)
	}
	// 只看现存记录的统计不含删掉的。
	if sum, _ := s.UsageSummaryBetween(ctx, 0, 0); sum.Requests != 1 || sum.TotalTokens != 10 {
		t.Fatalf("live summary = %+v", sum)
	}
}

func TestUsageOverviewQueries(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	const q = 15 * 60_000
	recs := []*UsageRecord{
		{RequestID: "1", AccountID: 1, StatusCode: 200, TotalTokens: 10, FirstTokenMs: i64(300), LatencyMs: 900, CreatedAt: 100},
		{RequestID: "2", AccountID: 1, StatusCode: 429, LatencyMs: 50, CreatedAt: 200,
			Detail: []byte(`{"error":{"kind":"rate_limit"}}`)},
		{RequestID: "3", AccountID: 2, StatusCode: 200, TotalTokens: 5, LatencyMs: 400, CreatedAt: q + 110},
		{RequestID: "4", StatusCode: 499, CreatedAt: q + 120, Detail: []byte(`{"error":{"kind":"canceled"}}`)},
		{RequestID: "5", AccountID: 2, StatusCode: 200, TotalTokens: 1, CreatedAt: 3 * q},
		{RequestID: "old", AccountID: 2, StatusCode: 200, CreatedAt: 50}, // 起点之前
	}
	for _, r := range recs {
		r.APIKeyID = 1
	}
	// 管理端发起的不算：账号检测失败、降智检测很慢。
	recs = append(recs,
		&UsageRecord{RequestID: "probe", AccountID: 1, APIKeyID: 0, StatusCode: 500, TotalTokens: 99, LatencyMs: 10, CreatedAt: 150,
			Detail: []byte(`{"error":{"kind":"server_error"}}`)},
		&UsageRecord{RequestID: "quiz", AccountID: 2, APIKeyID: -1, StatusCode: 200, TotalTokens: 50, LatencyMs: 60_000, CreatedAt: 160})
	if err := s.InsertUsage(ctx, recs...); err != nil {
		t.Fatal(err)
	}
	const since = 100

	sum, err := s.UsageSummaryBetween(ctx, since, q)
	if err != nil || sum.Requests != 2 || sum.Successes != 1 || sum.TotalTokens != 10 {
		t.Fatalf("summary [since, q) = %+v %v", sum, err)
	}

	health, err := s.UsageHealth(ctx, since, q)
	if err != nil {
		t.Fatal(err)
	}
	wantHealth := []HealthCount{
		{Bucket: since, OK: true, Count: 1},
		{Bucket: since, Kind: "rate_limit", Count: 1},
		{Bucket: since + q, OK: true, Count: 1},
		{Bucket: since + q, Kind: "canceled", Count: 1},
		{Bucket: since + 2*q, OK: true, Count: 1},
	}
	if !sameHealth(health, wantHealth) {
		t.Fatalf("health = %+v", health)
	}

	lat, err := s.UsageLatencies(ctx, since)
	if err != nil || len(lat) != 3 || lat[0].FirstTokenMs == nil || *lat[0].FirstTokenMs != 300 || lat[0].LatencyMs != 900 ||
		lat[1].FirstTokenMs != nil {
		t.Fatalf("latencies = %+v %v", lat, err)
	}

	accts, err := s.UsageByAccount(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	got := []AccountUsageStat{*accts[0], *accts[1]}
	want := []AccountUsageStat{
		{AccountID: 1, Requests: 2, Errors: 1, TotalTokens: 10, LastAt: 200, FirstTokenAvg: i64(300)},
		{AccountID: 2, Requests: 2, TotalTokens: 6, LastAt: 3 * q},
	}
	if len(accts) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("by account = %+v", got)
	}
}

// 平均速率按 Token 加权：（输出 + 推理）合计 ÷ 生成用时合计；没有首字或首字不小于总耗时时用总耗时；失败、太短、
// 生图不算。按模型、按账号的 SQL 和按条算（UsageLatencies + RateSample）的结果一致。
func TestUsageRate(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	recs := []*UsageRecord{
		{RequestModel: "a", StatusCode: 200, OutputTokens: 100, ThoughtsTokens: i64(100), FirstTokenMs: i64(200), LatencyMs: 2200, CreatedAt: 10}, // 200 / 2000
		{RequestModel: "a", StatusCode: 200, OutputTokens: 300, LatencyMs: 1000, CreatedAt: 11},                                                   // 没有首字：300 / 1000
		{RequestModel: "a", StatusCode: 200, OutputTokens: 50, FirstTokenMs: i64(1500), LatencyMs: 1000, CreatedAt: 12},                           // 首字不小于总耗时：50 / 1000
		{RequestModel: "a", StatusCode: 200, OutputTokens: 10, LatencyMs: 10, CreatedAt: 13},                                                      // 太短
		{RequestModel: "a", StatusCode: 500, OutputTokens: 999, LatencyMs: 10, CreatedAt: 14},                                                     // 失败
		{RequestModel: "img", Protocol: ProtocolOpenAIImages, StatusCode: 200, OutputTokens: 5000, LatencyMs: 1000, CreatedAt: 15},                // 生图
	}
	for i, r := range recs {
		r.RequestID = strconv.Itoa(i)
		r.APIKeyID = 1
		r.AccountID = 1
	}
	if err := s.InsertUsage(ctx, recs...); err != nil {
		t.Fatal(err)
	}
	models, err := s.UsageByModel(ctx, 0, true)
	if err != nil || len(models) != 2 {
		t.Fatalf("by model = %+v %v", models, err)
	}
	a, img := models[0], models[1]
	if a.Model != "a" || a.RateAvg == nil || *a.RateAvg != 137.5 || a.FirstTokenAvg == nil || *a.FirstTokenAvg != 850 {
		t.Fatalf("model a = %+v", a)
	}
	if img.RateAvg != nil || img.FirstTokenAvg != nil {
		t.Fatalf("model img = %+v", img)
	}
	accts, err := s.UsageByAccount(ctx, 0)
	if err != nil || len(accts) != 1 || accts[0].RateAvg == nil || *accts[0].RateAvg != 137.5 {
		t.Fatalf("by account = %+v %v", accts, err)
	}
	lat, err := s.UsageLatencies(ctx, 0)
	if err != nil || len(lat) != 5 || lat[0].GenTokens != 200 || lat[4].GenTokens != 0 {
		t.Fatalf("latencies = %+v %v", lat, err)
	}
	var tokens, ms int64
	for _, l := range lat {
		if tk, d, ok := l.RateSample(); ok {
			tokens += tk
			ms += d
		}
	}
	if r := RateOf(tokens, ms); r == nil || *r != 137.5 {
		t.Fatalf("rate from latencies = %v (%d / %d)", r, tokens, ms)
	}
	if r := RateOf(1, 3); r == nil || *r != 333.3 {
		t.Fatalf("RateOf(1, 3) = %v", r)
	}
	if RateOf(0, 0) != nil {
		t.Fatal("RateOf without samples should be nil")
	}
}

// sameHealth 比较分格结果，同一格里的顺序不论。
func sameHealth(got, want []HealthCount) bool {
	if len(got) != len(want) {
		return false
	}
	seen := map[HealthCount]int{}
	for _, h := range want {
		seen[h]++
	}
	for _, h := range got {
		if seen[h] == 0 {
			return false
		}
		seen[h]--
	}
	return true
}
