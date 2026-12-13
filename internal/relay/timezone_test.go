package relay

import (
	"testing"

	"github.com/shiceai/codex2api/internal/store"
)

// 请求里客户端时区换成什么：开关关着时不换；开着时用代理的时区，直连或代理没有时用默认，再没有就不换。
func TestRequestTimezone(t *testing.T) {
	on := Policy{TimezoneRewrite: true, TimezoneDefault: "America/New_York"}
	for _, c := range []struct {
		p    Policy
		zone string
		want string
	}{
		{on, "Asia/Tokyo", "Asia/Tokyo"},
		{on, "", "America/New_York"},
		{Policy{TimezoneRewrite: true}, "", ""},
		{Policy{TimezoneDefault: "America/New_York"}, "Asia/Tokyo", ""},
	} {
		if got := requestTimezone(c.p, &store.Account{ProxyTimezone: c.zone}); got != c.want {
			t.Errorf("%+v 代理时区 %q：得到 %q，应为 %q", c.p, c.zone, got, c.want)
		}
	}
	if !DefaultPolicy().TimezoneRewrite {
		t.Error("默认应开")
	}
}
