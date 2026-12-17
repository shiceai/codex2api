package codex

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 额度接口的点数：有点数或不限量才能用；到了超额上限、消费上限，或受限原因不是套餐额度用完时不能用；没报时为 nil。
func TestUsageCredits(t *testing.T) {
	cases := []struct {
		name, body string
		want       *upstream.Credits
	}{
		{"没报", `{}`, nil},
		{"没有点数（真实账号的形态）", `{"credits":{"balance":"0","unlimited":false,"has_credits":false,"approx_cloud_messages":[0,0],
			"approx_local_messages":[0,0],"overage_limit_reached":false},"spend_control":{"reached":false,"individual_limit":null},
			"rate_limit_reached_type":null}`, &upstream.Credits{Balance: "0"}},
		{"有点数", `{"credits":{"has_credits":true,"unlimited":false,"balance":"1234.5600"}}`,
			&upstream.Credits{Usable: true, Balance: "1234.5600"}},
		{"余额是数字", `{"credits":{"has_credits":true,"balance":12.5}}`, &upstream.Credits{Usable: true, Balance: "12.5"}},
		{"不限量", `{"credits":{"has_credits":false,"unlimited":true,"balance":null}}`, &upstream.Credits{Usable: true, Unlimited: true}},
		{"超额上限", `{"credits":{"has_credits":true,"balance":"5","overage_limit_reached":true}}`, &upstream.Credits{Balance: "5"}},
		{"消费上限", `{"credits":{"has_credits":true,"balance":"5"},"spend_control":{"reached":true}}`, &upstream.Credits{Balance: "5"}},
		{"套餐额度用完", `{"credits":{"has_credits":true,"balance":"5"},"rate_limit_reached_type":"rate_limit_reached"}`,
			&upstream.Credits{Usable: true, Balance: "5"}},
		{"工作区点数用完", `{"credits":{"has_credits":true,"balance":"5"},"rate_limit_reached_type":{"type":"workspace_owner_credits_depleted"}}`,
			&upstream.Credits{Balance: "5"}},
	}
	for _, c := range cases {
		var u usageResponse
		if err := json.Unmarshal([]byte(c.body), &u); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := u.credits()
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// 响应头的点数：HTTP 的布尔值是 False 这种写法；套餐额度不让用、用完了而有点数时是扣点数放行的。
func TestCreditsFromHeader(t *testing.T) {
	a := &Adapter{}
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	cases := []struct {
		name string
		h    http.Header
		want *upstream.Credits
		paid bool
	}{
		{"没有点数的头", hdr("x-codex-primary-used-percent", "28"), nil, false},
		{"HTTP（真实账号的形态）", hdr("x-codex-active-limit", "premium", "x-codex-credits-has-credits", "False",
			"x-codex-credits-balance", "0", "x-codex-credits-unlimited", "False"), &upstream.Credits{Balance: "0"}, false},
		{"有点数，套餐额度还能用", hdr("x-codex-credits-has-credits", "true", "x-codex-credits-unlimited", "false",
			"x-codex-credits-balance", "80", "x-codex-allowed", "true", "x-codex-limit-reached", "false"),
			&upstream.Credits{Usable: true, Balance: "80"}, false},
		{"套餐额度用完，扣点数", hdr("x-codex-active-limit", "codex", "x-codex-credits-has-credits", "true",
			"x-codex-credits-unlimited", "false", "x-codex-credits-balance", "79.5", "x-codex-allowed", "false",
			"x-codex-limit-reached", "true"), &upstream.Credits{Usable: true, Balance: "79.5"}, true},
		{"套餐额度用完，没有点数", hdr("x-codex-credits-has-credits", "false", "x-codex-credits-unlimited", "false",
			"x-codex-allowed", "false", "x-codex-limit-reached", "true"), &upstream.Credits{}, false},
		{"工作区点数用完", hdr("x-codex-credits-has-credits", "true", "x-codex-credits-unlimited", "false",
			"x-codex-rate-limit-reached-type", "workspace_member_credits_depleted"), &upstream.Credits{}, false},
	}
	for _, c := range cases {
		got, paid := a.CreditsFromHeader(c.h)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) || paid != c.paid {
			t.Errorf("%s: got %+v %v, want %+v %v", c.name, got, paid, c.want, c.paid)
		}
	}
}

// WebSocket 的 codex.rate_limits 事件：点数、套餐额度让不让用换成和 HTTP 同名的头；指明了别的计量项时额度让不让用
// 不换，点数照换。
func TestRateLimitHeadersCredits(t *testing.T) {
	a := &Adapter{}
	h := http.Header{}
	rateLimitHeaders([]byte(`{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"allowed":false,"limit_reached":true,
		"primary":{"used_percent":100,"window_minutes":10080,"reset_at":1800000000}},
		"credits":{"has_credits":true,"unlimited":false,"balance":"42"}}`), h)
	c, paid := a.CreditsFromHeader(h)
	if c == nil || !c.Usable || c.Balance != "42" || !paid || h.Get("X-Codex-Primary-Used-Percent") != "100" {
		t.Fatalf("事件换成的头不对：%v → %+v %v", h, c, paid)
	}

	h = http.Header{}
	rateLimitHeaders([]byte(`{"type":"codex.rate_limits","metered_limit_name":"codex_other","rate_limits":{"allowed":false,
		"limit_reached":true},"credits":{"has_credits":true,"unlimited":false,"balance":"42"}}`), h)
	if c, paid := a.CreditsFromHeader(h); c == nil || !c.Usable || paid || h.Get("X-Codex-Allowed") != "" {
		t.Fatalf("别的计量项不该换额度让不让用：%v → %+v %v", h, c, paid)
	}
}
