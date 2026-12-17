package relay

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 点数续用：套餐额度用完的账号没开点数续用时不派请求；开了、点数能用时派给它，扣点数放行的记进用量。点数用完（上游
// 拒绝、响应头报点数不能用）后冷却，重查到点数又能用时解除冷却、接着用。
func TestCreditsContinuation(t *testing.T) {
	old := creditRecheckGap
	creditRecheckGap = 0
	t.Cleanup(func() { creditRecheckGap = old })
	ctx := context.Background()
	e := newEnv(t, "a", "b")
	reset := time.Now().Add(time.Hour)
	out := upstream.QuotaWindow{Name: "每周", Remaining: 0, Reset: reset, Period: 7 * 24 * time.Hour}
	e.setQuota("a", out)
	e.setQuota("b", out)
	e.up.SetQuota("a", mockupstream.Window{Name: "每周", Remaining: 0, Reset: reset, Period: 7 * 24 * time.Hour})
	e.up.SetPaidCredits("a", mockupstream.PaidCredits{Usable: true, Balance: "10", Spent: true})
	credits := upstream.MarshalCredits(&upstream.Credits{Usable: true, Balance: "10"})
	if err := e.store.UpdateAccountSnapshot(ctx, e.ids["a"], store.AccountSnapshot{CreditsJSON: credits}, false); err != nil {
		t.Fatal(err)
	}
	if err := e.relay.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// 没开点数续用：两个账号的套餐额度都用完了，不发给上游。
	if _, _, _, err := e.generate("mock-standard", false); relayError(t, err) == nil || !errors.Is(err, ErrNoAccount) {
		t.Fatalf("没开点数续用应没号可用：%v", err)
	}
	if e.gen("a")+e.gen("b") != 0 {
		t.Fatal("不该发给上游")
	}

	// 开了：派给 a，用量记下扣了点数。
	if err := e.store.SetAccountUseCredits(ctx, e.ids["a"], true); err != nil {
		t.Fatal(err)
	}
	if err := e.relay.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	status, _, key, err := e.generate("mock-standard", false)
	if err != nil || status != http.StatusOK || key != "a" {
		t.Fatalf("开了点数续用：%d %s %v", status, key, err)
	}
	if recs := waitRecords(t, e, 2); !recs[0].Credits || recs[0].StatusCode != http.StatusOK {
		t.Fatalf("用量应记下扣了点数：%+v", recs[0])
	}

	// 点数用完：上游拒绝，响应头报点数不能用；冷却，重查后仍不能用就不解除。
	e.up.SetPaidCredits("a", mockupstream.PaidCredits{Balance: "0"})
	e.up.Script("a", mockupstream.QuotaExhausted)
	if _, _, _, err := e.generate("mock-standard", false); err == nil {
		t.Fatal("点数用完应失败")
	}
	e.relay.creditRechecks.close(ctx)
	if cds := e.relay.pool.Cooldowns()[e.ids["a"]]; len(cds) == 0 {
		t.Fatal("点数用完应冷却")
	}

	// 充了点数：重查后解除冷却，接着用。
	e.up.SetPaidCredits("a", mockupstream.PaidCredits{Usable: true, Balance: "50", Spent: true})
	acc, err := e.store.GetAccount(ctx, e.enc, e.ids["a"])
	if err != nil {
		t.Fatal(err)
	}
	e.relay.RecheckCredits(ctx, acc)
	if cds := e.relay.pool.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("充了点数应解除冷却：%v", cds)
	}
	if status, _, key, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK || key != "a" {
		t.Fatalf("充了点数后：%d %s %v", status, key, err)
	}
}

// waitRecords 等用量写进库（后台批量写），返回最近的记录（新的在前）。
func waitRecords(t *testing.T, e *env, n int) []*store.UsageRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs, err := e.store.RecentUsage(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) >= n {
			return recs
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到 %d 条用量：%d", n, len(recs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
