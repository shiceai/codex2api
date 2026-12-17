package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// 代理流量：同一小时累加、已删除的代理跳过；按小时查、合计；手动重置记下重置那一小时已记的字节；删代理一并删流量。
func TestProxyTraffic(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	enc := fakeEncryptor{}
	a := &Proxy{Name: "a", URL: "http://10.0.0.1:8080"}
	b := &Proxy{Name: "b", URL: "http://10.0.0.2:8080"}
	for _, p := range []*Proxy{a, b} {
		if err := s.CreateProxy(ctx, enc, p); err != nil {
			t.Fatal(err)
		}
	}
	const h = int64(3_600_000)
	add := func(hour int64, rows ...ProxyBytes) {
		t.Helper()
		if err := s.AddProxyTraffic(ctx, hour, rows); err != nil {
			t.Fatal(err)
		}
	}
	add(10*h, ProxyBytes{ProxyID: a.ID, Up: 1, Down: 10}, ProxyBytes{ProxyID: 999, Up: 5, Down: 5}) // 999 不存在，跳过
	add(10*h, ProxyBytes{ProxyID: a.ID, Up: 2, Down: 20})
	add(11*h, ProxyBytes{ProxyID: a.ID, Up: 4, Down: 40}, ProxyBytes{ProxyID: b.ID, Up: 7, Down: 70})

	got, err := s.ProxyTrafficSince(ctx, 10*h+5, a.ID) // 从所在小时起
	if err != nil {
		t.Fatal(err)
	}
	want := []ProxyTrafficHour{
		{ProxyBytes: ProxyBytes{ProxyID: a.ID, Up: 3, Down: 30}, Hour: 10 * h},
		{ProxyBytes: ProxyBytes{ProxyID: a.ID, Up: 4, Down: 40}, Hour: 11 * h},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("a 的小时流量 = %+v", got)
	}
	if all, _ := s.ProxyTrafficSince(ctx, 11*h, 0); len(all) != 2 {
		t.Fatalf("全部代理 11 点起 = %+v", all)
	}
	totals, err := s.ProxyTrafficTotals(ctx)
	if err != nil || !reflect.DeepEqual(totals, []ProxyBytes{{ProxyID: a.ID, Up: 7, Down: 70}, {ProxyID: b.ID, Up: 7, Down: 70}}) {
		t.Fatalf("合计 = %+v %v", totals, err)
	}

	// 11 点半手动重置：记下 11 点这一小时已记的 4、40。
	if err := s.ResetProxyTraffic(ctx, a.ID, 11*h+1800_000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProxyTrafficCycle(ctx, a.ID, 5); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetProxy(ctx, enc, a.ID)
	if err != nil || p.TrafficResetAt != 11*h+1800_000 || p.TrafficResetUp != 4 || p.TrafficResetDown != 40 || p.TrafficCycleDay != 5 {
		t.Fatalf("重置后 = %+v %v", p, err)
	}
	if p, _ := s.GetProxy(ctx, enc, b.ID); p.TrafficCycleDay != 1 || p.TrafficResetAt != 0 {
		t.Fatalf("没改过的代理按自然月 = %+v", p)
	}
	if err := s.ResetProxyTraffic(ctx, 999, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重置不存在的代理 = %v", err)
	}
	if err := s.SetProxyTrafficCycle(ctx, 999, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("设不存在的代理 = %v", err)
	}

	if err := s.DeleteProxy(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if totals, _ := s.ProxyTrafficTotals(ctx); len(totals) != 1 || totals[0].ProxyID != a.ID {
		t.Fatalf("删除代理后应一并删除它的流量：%+v", totals)
	}
}
