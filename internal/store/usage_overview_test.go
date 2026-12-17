package store

import (
	"context"
	"reflect"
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
