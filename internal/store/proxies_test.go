package store

import (
	"context"
	"testing"
)

// 代理的时区：测出的出口时区随测试更新（这次没测出时，出口没变就留着、变了就清掉），手动指定的优先；
// 换地址清掉测出的、保留手动的；账号读出的是生效的那个。
func TestProxyTimezone(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	p := &Proxy{Name: "p", URL: "http://10.0.0.1:8080"}
	if err := s.CreateProxy(ctx, enc, p); err != nil {
		t.Fatal(err)
	}
	a := &Account{Identity: "u1", Credential: "tok"}
	if err := s.CreateAccount(ctx, enc, a); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountsProxy(ctx, map[int64]int64{a.ID: p.ID}); err != nil {
		t.Fatal(err)
	}
	check := func(step, egress, manual, account string) {
		t.Helper()
		got, err := s.GetProxy(ctx, enc, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		acc, err := s.GetAccount(ctx, enc, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.EgressTimezone != egress || got.Timezone != manual || acc.ProxyTimezone != account {
			t.Fatalf("%s：出口 %q 手动 %q 账号 %q，应为 %q %q %q", step, got.EgressTimezone, got.Timezone, acc.ProxyTimezone, egress, manual, account)
		}
	}
	check("新代理", "", "", "")
	mustCheck := func(c ProxyCheck) {
		t.Helper()
		if err := s.SetProxyCheck(ctx, p.ID, c); err != nil {
			t.Fatal(err)
		}
	}
	mustCheck(ProxyCheck{IP: "203.0.113.1", Timezone: "Asia/Tokyo"})
	check("测出时区", "Asia/Tokyo", "", "Asia/Tokyo")
	mustCheck(ProxyCheck{IP: "203.0.113.1"})
	check("出口没变、这次没测出", "Asia/Tokyo", "", "Asia/Tokyo")
	mustCheck(ProxyCheck{Error: "连不上代理"})
	check("连不上代理", "Asia/Tokyo", "", "Asia/Tokyo")
	if err := s.UpdateProxy(ctx, enc, p.ID, "p", p.URL, "America/New_York"); err != nil {
		t.Fatal(err)
	}
	check("手动指定", "Asia/Tokyo", "America/New_York", "America/New_York")
	mustCheck(ProxyCheck{IP: "203.0.113.2"})
	check("出口变了、没测出", "", "America/New_York", "America/New_York")
	mustCheck(ProxyCheck{IP: "203.0.113.2", Timezone: "America/Chicago"})
	if err := s.UpdateProxy(ctx, enc, p.ID, "p", "http://10.0.0.2:8080", "America/New_York"); err != nil {
		t.Fatal(err)
	}
	check("换地址", "", "America/New_York", "America/New_York")
	mustCheck(ProxyCheck{IP: "203.0.113.3", Timezone: "Europe/London"})
	if err := s.UpdateProxy(ctx, enc, p.ID, "p", "http://10.0.0.2:8080", ""); err != nil {
		t.Fatal(err)
	}
	check("改回跟随出口", "Europe/London", "", "Europe/London")
}
