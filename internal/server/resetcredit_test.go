package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/relay"
)

// 额度重置卡：账号视图带可用张数（没有重置卡的为 null）；列卡顺带记张数；用卡后额度回满、张数减一、额度耗尽的冷却
// 解除；同一个幂等键重发回 already_redeemed，额度没用掉时回 nothing_to_reset、卡不扣。
func TestResetCredits(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	now := time.Now()
	expires := now.Add(48 * time.Hour).Truncate(time.Millisecond)
	up.SetResetCredits("tok_rc",
		mockupstream.ResetCredit{ID: "c1", Status: "available", Title: "Usage limit reset", Granted: now.Add(-time.Hour), Expires: expires},
		mockupstream.ResetCredit{ID: "c2", Status: "available", Granted: now.Add(-time.Hour)},
		mockupstream.ResetCredit{ID: "c0", Status: "redeemed", Granted: now.Add(-48 * time.Hour)})
	plain := importTestAccount(t, srv, "tok_plain")
	id := importTestAccount(t, srv, "tok_rc")

	type account struct {
		ID           int64 `json:"id"`
		ResetCredits *int  `json:"reset_credits"`
		Quota        []struct {
			Remaining float64 `json:"remaining"`
		} `json:"quota"`
	}
	accounts := func() map[int64]account {
		var out struct {
			Accounts []account `json:"accounts"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &out)
		m := map[int64]account{}
		for _, a := range out.Accounts {
			m[a.ID] = a
		}
		return m
	}
	list := accounts()
	if list[plain].ResetCredits != nil {
		t.Fatalf("没有重置卡的账号应为 null：%d", *list[plain].ResetCredits)
	}
	if n := list[id].ResetCredits; n == nil || *n != 2 {
		t.Fatalf("导入时应记下可用张数 2：%v", n)
	}

	var credits struct {
		Credits   []resetCreditView `json:"credits"`
		Available int               `json:"available"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/reset-credits", nil, ""), &credits)
	if credits.Available != 2 || len(credits.Credits) != 3 || credits.Credits[0].ID != "c1" || credits.Credits[0].Title != "Usage limit reset" ||
		credits.Credits[0].ExpiresAt != expires.UnixMilli() || credits.Credits[1].ExpiresAt != 0 || credits.Credits[2].Status != "redeemed" {
		t.Fatalf("列卡结果：%+v", credits)
	}

	// 额度用完：生成请求回额度耗尽，账号冷却；额度窗口记成用完。
	secret := createTestKey(t, srv, `{"name":"rc"}`)
	up.SetQuota("tok_plain", mockupstream.DefaultQuota(now)...)
	if resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/"+strconv.FormatInt(plain, 10)+"/disable", nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("停用 tok_plain：%d", resp.StatusCode)
	}
	up.Script("tok_rc", mockupstream.QuotaExhausted)
	up.SetQuota("tok_rc", mockupstream.Window{Name: "每周", Remaining: 0, Reset: now.Add(72 * time.Hour), Period: 7 * 24 * time.Hour})
	resp := doReq(t, srv, http.MethodPost, "/v1/responses", map[string]string{"Authorization": "Bearer " + secret}, responsesBody("hi"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("额度耗尽应回 429：%d %s", resp.StatusCode, readBody(resp))
	}
	resp.Body.Close()
	if len(svc.relay.Cooldowns()[id]) == 0 {
		t.Fatal("额度耗尽后应冷却")
	}
	time.Sleep(5 * time.Millisecond) // 额度查询时间要晚于冷却开始（毫秒）

	use := func(key, credit string) (int, string, account) {
		var out struct {
			Outcome string  `json:"outcome"`
			Account account `json:"account"`
			Error   string  `json:"error"`
		}
		resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/reset-credits/use", nil,
			`{"key":"`+key+`","credit_id":"`+credit+`"}`)
		status := resp.StatusCode
		decode(t, resp, &out)
		if out.Error != "" {
			return status, out.Error, out.Account
		}
		return status, out.Outcome, out.Account
	}
	key := "11111111-1111-4111-8111-111111111111"
	status, outcome, a := use(key, "c1")
	if status != http.StatusOK || outcome != "reset" || a.ResetCredits == nil || *a.ResetCredits != 1 || len(a.Quota) != 1 || a.Quota[0].Remaining != 1 {
		t.Fatalf("用卡后额度应回满、剩 1 张：%d %s %+v", status, outcome, a)
	}
	if cds := svc.relay.Cooldowns()[id]; len(cds) != 0 {
		t.Fatalf("额度回满后应解除冷却：%+v", cds)
	}
	if _, outcome, _ = use(key, "c1"); outcome != "already_redeemed" {
		t.Fatalf("同一个键重发应回 already_redeemed：%s", outcome)
	}
	if _, outcome, a = use("22222222-2222-4222-8222-222222222222", ""); outcome != "nothing_to_reset" || *a.ResetCredits != 1 {
		t.Fatalf("额度没用掉时应回 nothing_to_reset、卡不扣：%s %+v", outcome, a)
	}
	if status, _, _ = use("bad key", ""); status != http.StatusBadRequest {
		t.Fatalf("幂等键不对应回 400：%d", status)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/accounts/999/reset-credits", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("账号不存在应回 404：%d", resp.StatusCode)
	}
	// 上游拒绝令牌：强制刷新后重试一次，仍被拒时提示凭据问题。
	up.FailControl("tok_plain", mockupstream.InvalidToken)
	resp = doReq(t, srv, http.MethodGet, "/api/admin/accounts/"+strconv.FormatInt(plain, 10)+"/reset-credits", nil, "")
	if body := readBody(resp); resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "凭据") {
		t.Fatalf("凭据被拒应回 502 并说明：%d %s", resp.StatusCode, body)
	}
	if _, control := up.Calls("tok_plain"); control < 2 {
		t.Fatalf("令牌被拒后应强制刷新再试一次：%d", control)
	}
}

// 自动使用重置卡：全局设置默认关、阈值 0、到期前 60 分钟，范围有校验；账号能单独开关、清除覆盖，列表带全局开关；
// 自动用卡后的通知写明账号、卡和原因。
func TestResetCreditAutoSettings(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	var sched struct {
		Settings schedulingView `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &sched)
	if s := sched.Settings; s.ResetCreditAuto || s.ResetCreditMaxRemaining != 0 || s.ResetCreditLeadMinutes != 60 {
		t.Fatalf("默认值不对：%+v", s)
	}
	for _, body := range []string{`{"reset_credit_max_remaining":51}`, `{"reset_credit_lead_minutes":1441}`, `{"reset_credit_lead_minutes":-1}`} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应被拒绝：%d", body, resp.StatusCode)
		}
	}
	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil,
		`{"reset_credit_auto":true,"reset_credit_max_remaining":5,"reset_credit_lead_minutes":0}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存失败：%d %s", resp.StatusCode, readBody(resp))
	}
	resp.Body.Close()
	if a := svc.relay.Policy().ResetCreditAuto; !a.Enabled || a.MaxRemaining != 0.05 || a.Lead != 0 {
		t.Fatalf("没有生效：%+v", a)
	}

	id := importTestAccount(t, srv, "tok_auto")
	path := "/api/admin/accounts/" + strconv.FormatInt(id, 10) + "/settings"
	auto := func() (string, bool) {
		var out struct {
			Accounts []struct {
				ID   int64  `json:"id"`
				Auto string `json:"auto_reset_credits"`
			} `json:"accounts"`
			Global bool `json:"reset_credit_auto"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &out)
		for _, a := range out.Accounts {
			if a.ID == id {
				return a.Auto, out.Global
			}
		}
		t.Fatal("账号不在列表里")
		return "", false
	}
	if v, global := auto(); v != "" || !global {
		t.Fatalf("没设时应跟随全局（开）：%q %v", v, global)
	}
	for _, v := range []string{"off", "on", ""} {
		resp := doReq(t, srv, http.MethodPut, path, nil, `{"auto_reset_credits":"`+v+`"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("设成 %q 失败：%d %s", v, resp.StatusCode, readBody(resp))
		}
		resp.Body.Close()
		if got, _ := auto(); got != v {
			t.Fatalf("应为 %q，实际 %q", v, got)
		}
	}
	if resp := doReq(t, srv, http.MethodPut, path, nil, `{"auto_reset_credits":"yes"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("不认识的值应被拒绝：%d", resp.StatusCode)
	}

	m, ok := svc.relayEventMessage(t.Context(), relay.Event{Type: relay.EventResetCreditUsed, AccountID: id, Credit: "Full reset", Rule: relay.ResetRuleExpiry})
	if !ok || m.Event != notify.EventResetCredit || m.Title != "已自动使用额度重置卡" {
		t.Fatalf("通知不对：%+v", m)
	}
	text := ""
	for _, f := range m.Fields {
		text += f.Label + "=" + f.Value + ";"
	}
	if !strings.Contains(text, "重置卡=Full reset;") || !strings.Contains(text, "原因=卡快到期;") {
		t.Fatalf("通知字段不对：%s", text)
	}
}
