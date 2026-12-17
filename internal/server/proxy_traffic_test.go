package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/store"
)

// 本期的起点：最近一个不晚于现在的重置日零点，那个月没有这一天时用月底，跨年往前推。
func TestCycleStart(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	at := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, loc) }
	for _, c := range []struct {
		now  time.Time
		day  int
		want time.Time
	}{
		{at(2026, 12, 17, 9), 1, at(2026, 12, 1, 0)},
		{at(2026, 3, 10, 9), 31, at(2026, 2, 28, 0)},
		{at(2026, 3, 31, 9), 31, at(2026, 3, 31, 0)},
		{at(2026, 1, 3, 9), 5, at(2025, 12, 5, 0)},
		{at(2026, 1, 5, 0), 5, at(2026, 1, 5, 0)},
	} {
		if got := cycleStart(c.now, c.day); !got.Equal(c.want) {
			t.Errorf("%s 每月 %d 号：%s，应为 %s", c.now, c.day, got, c.want)
		}
	}
}

// 今日、本期、累计：本期从重置日零点起；手动重置后从重置时起，重置那一小时扣掉重置前已记的。
func TestProxyTrafficPeriods(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
	h := func(day, hour int) int64 { return time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC).UnixMilli() }
	row := func(id, hour, up, down int64) store.ProxyTrafficHour {
		return store.ProxyTrafficHour{ProxyBytes: store.ProxyBytes{ProxyID: id, Up: up, Down: down}, Hour: hour}
	}
	proxies := []*store.Proxy{
		{ID: 1, TrafficCycleDay: 15},
		{ID: 2, TrafficCycleDay: 1, TrafficResetAt: h(17, 9) + 20*60_000, TrafficResetUp: 3, TrafficResetDown: 30},
		{ID: 3, TrafficCycleDay: 1},
	}
	hours := []store.ProxyTrafficHour{
		row(1, h(14, 23), 1, 10), // 上一期
		row(1, h(15, 0), 2, 20),
		row(1, h(17, 9), 4, 40),
		row(2, h(16, 8), 1, 10),
		row(2, h(17, 9), 5, 50), // 重置那一小时：重置前已记 3、30
		row(2, h(17, 10), 1, 10),
	}
	totals := []store.ProxyBytes{{ProxyID: 1, Up: 100, Down: 1000}, {ProxyID: 2, Up: 7, Down: 70}}
	got := proxyTraffic(proxies, hours, totals, now)
	want := []proxyTrafficView{
		{ProxyID: 1, Today: trafficBytes{4, 40}, Period: trafficBytes{6, 60}, PeriodStart: h(15, 0), Total: trafficBytes{100, 1000}, CycleDay: 15},
		{ProxyID: 2, Today: trafficBytes{6, 60}, Period: trafficBytes{3, 30}, PeriodStart: proxies[1].TrafficResetAt,
			Total: trafficBytes{7, 70}, CycleDay: 1, ResetAt: proxies[1].TrafficResetAt},
		{ProxyID: 3, PeriodStart: h(1, 0), CycleDay: 1},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("代理 %d = %+v，应为 %+v", want[i].ProxyID, got[i], want[i])
		}
	}

	// 按天汇总：连续 3 天，没有流量的天是 0。
	days := trafficDays(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), 3, hours[1:3])
	if len(days) != 3 || days[0].Up != 2 || days[1].Up != 0 || days[2].Up != 4 || days[2].Start != h(17, 0) {
		t.Fatalf("每天 = %+v", days)
	}
}

// 管理接口：经代理的请求计流量；设重置日、手动重置；改了地址后旧地址上的流量仍记到这个代理。
func TestProxyTrafficAPI(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	proxy, _ := testForwardProxy(t)
	body, _ := json.Marshal(map[string]string{"text": proxy.URL})
	readBody(doReq(t, srv, http.MethodPost, "/api/admin/proxies", nil, string(body)))
	list, _ := listProxies(t, srv)
	id := strconv.FormatInt(list[0].ID, 10)
	postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1","proxy":{"mode":"auto"}}`)

	type view struct {
		Today       trafficBytes `json:"today"`
		Period      trafficBytes `json:"period"`
		PeriodStart int64        `json:"period_start"`
		Total       trafficBytes `json:"total"`
		CycleDay    int          `json:"cycle_day"`
		ResetAt     int64        `json:"reset_at"`
	}
	get := func() view {
		t.Helper()
		var out struct {
			Proxies []view `json:"proxies"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/proxies/traffic?tz=Asia/Shanghai", nil, ""), &out)
		if len(out.Proxies) != 1 {
			t.Fatalf("proxies = %+v", out.Proxies)
		}
		return out.Proxies[0]
	}
	v := get()
	if v.Today.Up <= 0 || v.Today.Down <= 0 || v.Period != v.Today || v.Total != v.Today || v.CycleDay != 1 {
		t.Fatalf("导入时经代理查额度、模型目录的流量 = %+v", v)
	}

	code := func(method, path, body string) int {
		t.Helper()
		resp := doReq(t, srv, method, path, nil, body)
		readBody(resp)
		return resp.StatusCode
	}
	for path, want := range map[string]int{
		"/api/admin/proxies/traffic?tz=Nowhere/City":       http.StatusBadRequest,
		"/api/admin/proxies/" + id + "/traffic?days=0":     http.StatusBadRequest,
		"/api/admin/proxies/999/traffic":                   http.StatusNotFound,
		"/api/admin/proxies/" + id + "/traffic?days=7&tz=": http.StatusOK,
	} {
		if got := code(http.MethodGet, path, ""); got != want {
			t.Errorf("GET %s = %d，应为 %d", path, got, want)
		}
	}
	if c := code(http.MethodPut, "/api/admin/proxies/"+id+"/traffic", `{"cycle_day":32}`); c != http.StatusBadRequest {
		t.Fatalf("重置日 32 = %d", c)
	}
	if c := code(http.MethodPut, "/api/admin/proxies/"+id+"/traffic", `{"cycle_day":15}`); c != http.StatusNoContent {
		t.Fatalf("设重置日 = %d", c)
	}
	if c := code(http.MethodPost, "/api/admin/proxies/"+id+"/traffic/reset", ""); c != http.StatusNoContent {
		t.Fatalf("手动重置 = %d", c)
	}
	after := get()
	if after.Period != (trafficBytes{}) || after.Today != v.Today || after.Total != v.Total || after.CycleDay != 15 ||
		after.ResetAt == 0 || after.PeriodStart != after.ResetAt {
		t.Fatalf("重置后 = %+v", after)
	}

	// 改地址：旧地址上还连着的连接继续计到旧地址，仍记到这个代理上。
	tr := svc.relay.Routes().Traffic()
	tr.Put(proxy.URL, outbound.Bytes{Up: 5, Down: 50})
	if c := code(http.MethodPut, "/api/admin/proxies/"+id, `{"url":"10.0.0.9:8080"}`); c != http.StatusOK {
		t.Fatalf("改地址 = %d", c)
	}
	tr.Put(proxy.URL, outbound.Bytes{Up: 1, Down: 10})
	if got := get(); got.Period != (trafficBytes{6, 60}) || got.Total.Up != v.Total.Up+6 {
		t.Fatalf("改地址前后旧地址上的流量 = %+v", got)
	}

	var daily struct {
		Traffic view             `json:"traffic"`
		Days    []trafficDayView `json:"days"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/proxies/"+id+"/traffic?tz=Asia/Shanghai&days=7", nil, ""), &daily)
	if len(daily.Days) != 7 || daily.Days[6].trafficBytes != daily.Traffic.Today || daily.Traffic.Period != (trafficBytes{6, 60}) {
		t.Fatalf("每天 = %+v", daily)
	}
}
