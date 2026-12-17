package store

import (
	"context"
	"testing"
)

// 额度读数：重复的跳过，按窗口和时间段读，只留最近 40 天，删账号连带删；用量按账号和完成时间段合计，扣点数放行的不算。
func TestQuotaSamples(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	a := &Account{Identity: "id-a", Credential: "cred-a"}
	if err := s.CreateAccount(ctx, fakeEncryptor{}, a); err != nil {
		t.Fatal(err)
	}
	const week, day = int64(7 * 86400_000), int64(86400_000)
	add := func(qs ...QuotaSample) {
		t.Helper()
		for i := range qs {
			qs[i].AccountID = a.ID
		}
		if err := s.AddQuotaSamples(ctx, qs); err != nil {
			t.Fatal(err)
		}
	}
	read := func(period, since, until int64) []QuotaSample {
		t.Helper()
		got, err := s.QuotaSamples(ctx, a.ID, period, since, until)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	add(QuotaSample{PeriodMs: week, ObservedAt: 1000, Remaining: 0.9, ResetAt: 5000},
		QuotaSample{PeriodMs: week, ObservedAt: 2000, Remaining: 0.8, ResetAt: 5000},
		QuotaSample{PeriodMs: 30 * day, ObservedAt: 2000, Remaining: 0.5, ResetAt: 9000})
	add(QuotaSample{PeriodMs: week, ObservedAt: 2000, Remaining: 0.1, ResetAt: 1}) // 同一时间的已有，跳过
	got := read(week, 0, 3000)
	if len(got) != 2 || got[0].ObservedAt != 1000 || got[1].Remaining != 0.8 || got[1].ResetAt != 5000 {
		t.Fatalf("samples = %+v", got)
	}
	if got := read(week, 1500, 3000); len(got) != 1 || got[0].ObservedAt != 2000 {
		t.Fatalf("since: %+v", got)
	}
	if got := read(week, 0, 2000); len(got) != 1 || got[0].ObservedAt != 1000 {
		t.Fatalf("until: %+v", got)
	}
	// 新的一条比旧的晚 40 天以上：旧的删掉。
	add(QuotaSample{PeriodMs: week, ObservedAt: 1500 + 40*day, Remaining: 0.7, ResetAt: 41 * day})
	if got := read(week, 0, 50*day); len(got) != 2 || got[0].ObservedAt != 2000 {
		t.Fatalf("after purge: %+v", got)
	}

	cost := int64(500)
	if err := s.InsertUsage(ctx,
		&UsageRecord{RequestID: "r1", AccountID: a.ID, TotalTokens: 100, CostNanos: &cost, CreatedAt: 1000},
		&UsageRecord{RequestID: "r2", AccountID: a.ID, TotalTokens: 40, CreatedAt: 1500},
		&UsageRecord{RequestID: "r3", AccountID: a.ID, StatusCode: 429, CreatedAt: 1600},
		&UsageRecord{RequestID: "r4", AccountID: a.ID, TotalTokens: 7, CostNanos: &cost, CreatedAt: 2000},
		&UsageRecord{RequestID: "r5", AccountID: a.ID + 1, TotalTokens: 9, CreatedAt: 1200},
		&UsageRecord{RequestID: "r6", AccountID: a.ID, TotalTokens: 30, CostNanos: &cost, CreatedAt: 1700, Credits: true}, // 扣点数的不算
	); err != nil {
		t.Fatal(err)
	}
	u, err := s.AccountUsageBetween(ctx, a.ID, 1000, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if u != (UsageSum{Requests: 2, Tokens: 140, CostNanos: 500, Unpriced: 1}) || !u.Priced() {
		t.Fatalf("usage = %+v", u)
	}
	if u, _ := s.AccountUsageBetween(ctx, a.ID, 1400, 1700); u.Priced() || u.Requests != 1 {
		t.Fatalf("unpriced only: %+v", u)
	}

	if err := s.DeleteAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := read(week, 0, 50*day); len(got) != 0 {
		t.Fatalf("after delete: %+v", got)
	}
}
