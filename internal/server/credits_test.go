package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 点数续用：账号带上点数余额；套餐额度用完的账号没开时算冷却，打开后马上查点数、在扣点数接着用，关掉立刻停。
func TestAccountUseCredits(t *testing.T) {
	up := mockupstream.NewServer()
	const token = "tok_credits"
	up.SetQuota(token, mockupstream.Window{Name: "5 小时", Remaining: 0, Reset: time.Now().Add(time.Hour), Period: 5 * time.Hour})
	up.SetPaidCredits(token, mockupstream.PaidCredits{Usable: true, Balance: "12.5"})
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	id := importTestAccount(t, srv, token)
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/settings"
	type view struct {
		ID         int64             `json:"id"`
		State      string            `json:"state"`
		Credits    *upstream.Credits `json:"credits"`
		UseCredits bool              `json:"use_credits"`
		OnCredits  bool              `json:"on_credits"`
	}
	get := func() view {
		var out struct {
			Accounts []view `json:"accounts"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &out)
		for _, a := range out.Accounts {
			if a.ID == id {
				return a
			}
		}
		t.Fatal("账号不在列表里")
		return view{}
	}
	if a := get(); a.Credits == nil || !a.Credits.Usable || a.Credits.Balance != "12.5" || a.UseCredits || a.OnCredits || a.State != stateCooling {
		t.Fatalf("没开点数续用时：%+v", a)
	}

	// 打开时上游的点数已经用完：按重查的结果，不接着用。
	up.SetPaidCredits(token, mockupstream.PaidCredits{Balance: "0"})
	put := func(body string) view {
		t.Helper()
		var out struct {
			Account view `json:"account"`
		}
		resp := doReq(t, srv, http.MethodPut, path, nil, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s 失败：%d %s", body, resp.StatusCode, readBody(resp))
		}
		decode(t, resp, &out)
		return out.Account
	}
	if a := put(`{"use_credits":true}`); !a.UseCredits || a.OnCredits || a.Credits == nil || a.Credits.Usable || a.State != stateCooling {
		t.Fatalf("点数用完时打开：%+v", a)
	}
	up.SetPaidCredits(token, mockupstream.PaidCredits{Usable: true, Balance: "30"})
	if a := put(`{"use_credits":true}`); !a.OnCredits || a.Credits.Balance != "30" || a.State != stateOK {
		t.Fatalf("点数能用时打开：%+v", a)
	}
	if a := get(); !a.OnCredits || a.State != stateOK {
		t.Fatalf("列表里应在扣点数接着用：%+v", a)
	}
	if a := put(`{"use_credits":false}`); a.UseCredits || a.OnCredits || a.State != stateCooling {
		t.Fatalf("关掉后：%+v", a)
	}
}
