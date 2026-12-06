package relay

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 响应头里带了额度：号池马上换上，库里按账号限频写（一分钟内第二次只改内存）。
func TestQuotaFromHeader(t *testing.T) {
	e := newEnv(t, "a")
	id := e.ids["a"]
	poolQuota := func() float64 {
		for _, a := range e.relay.pool.Accounts() {
			if a.ID == id {
				rem, _ := a.QuotaLeft("")
				return rem
			}
		}
		t.Fatal("account not in pool")
		return 0
	}
	storedQuota := func() float64 {
		e.relay.quotaHeaders.close(context.Background()) // 等后台写库做完
		acc, err := e.store.GetAccount(context.Background(), e.enc, id)
		if err != nil {
			t.Fatal(err)
		}
		rem, _, _ := upstream.QuotaFor(upstream.UnmarshalQuota(acc.QuotaJSON), "")
		return rem
	}
	before := poolQuota()

	e.up.SetHeaderQuota("a", mockupstream.Window{Name: "5 小时", Remaining: 0.3, Period: 5 * time.Hour})
	if status, _, _, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK {
		t.Fatalf("generate: %d %v", status, err)
	}
	if got := poolQuota(); got != 0.3 || before == 0.3 {
		t.Fatalf("号池里的额度应换成响应头的：%v（之前 %v）", got, before)
	}
	if got := storedQuota(); got != 0.3 {
		t.Fatalf("第一次应落库：%v", got)
	}

	e.up.SetHeaderQuota("a", mockupstream.Window{Name: "5 小时", Remaining: 0.2, Period: 5 * time.Hour})
	if status, _, _, err := e.generate("mock-standard", false); err != nil || status != http.StatusOK {
		t.Fatalf("generate: %d %v", status, err)
	}
	if got := poolQuota(); got != 0.2 {
		t.Fatalf("号池里的额度应再次更新：%v", got)
	}
	if got := storedQuota(); got != 0.3 {
		t.Fatalf("一分钟内不应再落库：%v", got)
	}
}
