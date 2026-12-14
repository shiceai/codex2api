package codex

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度重置卡：额度接口报可用张数（没报时 0 张）；查卡认出状态、标题、时间（到期时间 null 为不过期）；用卡的请求体
// 字段顺序同 CLI、没指定卡时不带 credit_id，请求头带令牌和账号；结果按 code 认，认不出的报错；上游拒绝时是 *Failure。
func TestResetCredits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := &fakeBackend{}
	a, hc := newTestAdapter(t, f, now)
	acc := upstream.Account{Credential: (&credential{AccessToken: accessToken(t, now.Add(time.Hour), "plus"), AccountID: "acct-1"}).encode()}
	ctx := context.Background()

	snap, err := a.Refresh(ctx, hc, acc, "tok", upstream.PartQuota)
	if err != nil || snap.ResetCredits == nil || *snap.ResetCredits != 2 {
		t.Fatalf("额度接口应报 2 张：%v %v", snap.ResetCredits, err)
	}
	if n := (&usageResponse{}).resetCredits(); *n != 0 {
		t.Fatalf("额度接口没报时应为 0 张：%d", *n)
	}

	credits, available, err := a.ResetCredits(ctx, hc, acc, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if available != 1 || len(credits) != 2 {
		t.Fatalf("查卡结果：%d %+v", available, credits)
	}
	c1, c2 := credits[0], credits[1]
	if c1.ID != "c1" || c1.Status != upstream.ResetCreditAvailable || c1.Title != "Usage limit reset" || c1.Description == "" ||
		!c1.GrantedAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !c1.ExpiresAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 5e8, time.UTC)) {
		t.Fatalf("第一张卡：%+v", c1)
	}
	if c2.Status != upstream.ResetCreditRedeemed || c2.Title != "" || !c2.ExpiresAt.IsZero() {
		t.Fatalf("第二张卡：%+v", c2)
	}
	if h := f.lastHeader; h.Get("Authorization") != "Bearer tok" || h.Get("Chatgpt-Account-Id") != "acct-1" || h.Get("Originator") != "" {
		t.Fatalf("查卡的请求头：%v", h)
	}

	out, err := a.UseResetCredit(ctx, hc, acc, "tok", "key-1", "c1")
	if err != nil || out != upstream.ResetDone {
		t.Fatalf("用卡：%s %v", out, err)
	}
	if f.resetBody != `{"redeem_request_id":"key-1","credit_id":"c1"}` {
		t.Fatalf("用卡的请求体：%s", f.resetBody)
	}
	if h := f.resetHeader; h.Get("Content-Type") != "application/json" || h.Get("Authorization") != "Bearer tok" ||
		h.Get("Chatgpt-Account-Id") != "acct-1" || h.Get("Accept") != "*/*" || h.Get("Content-Encoding") != "" {
		t.Fatalf("用卡的请求头：%v", h)
	}
	f.resetCode = "nothing_to_reset"
	if out, err = a.UseResetCredit(ctx, hc, acc, "tok", "key-2", ""); err != nil || out != upstream.ResetNothing ||
		f.resetBody != `{"redeem_request_id":"key-2"}` {
		t.Fatalf("没指定卡：%s %v %s", out, err, f.resetBody)
	}
	f.resetCode = "something_new"
	if _, err = a.UseResetCredit(ctx, hc, acc, "tok", "key-3", ""); err == nil {
		t.Fatal("认不出的结果应报错")
	}
	f.resetStatus = http.StatusUnauthorized
	var fail *upstream.Failure
	if _, err = a.UseResetCredit(ctx, hc, acc, "tok", "key-4", ""); !errors.As(err, &fail) || fail.Kind != upstream.KindUnauthorized {
		t.Fatalf("上游拒绝令牌应是 401 的 *Failure：%v", err)
	}
}
