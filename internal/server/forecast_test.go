package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
)

// 额度预测接口：刚导入的账号（本周期中途加入）有依据的每周窗口、每月按每周折算，都还没法预测；没有的账号 404。
func TestQuotaForecastAPI(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	id := importTestAccount(t, srv, "tok_fc")

	var out struct {
		Forecasts []forecastView `json:"forecasts"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/quota-forecast", nil, ""), &out)
	if len(out.Forecasts) != 2 {
		t.Fatalf("forecasts = %+v", out.Forecasts)
	}
	w, m := out.Forecasts[0], out.Forecasts[1]
	if w.Period != "week" || w.Days != 7 || w.Extrapolated || w.Source == nil || w.Source.Name != "每周" || w.Source.Used != 0.25 {
		t.Fatalf("weekly = %+v source %+v", w, w.Source)
	}
	if w.Reason != "账号在本周期中途加入，再用掉 5% 后能预测" || w.Tokens != 0 || w.CostNanos != nil || w.Source.CostNanos != nil {
		t.Fatalf("weekly = %+v", w)
	}
	if m.Period != "month" || m.Days != 30 || !m.Extrapolated || m.Reason != w.Reason {
		t.Fatalf("monthly = %+v", m)
	}

	if res := doReq(t, srv, http.MethodGet, "/api/admin/accounts/99999/quota-forecast", nil, ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing account: %d", res.StatusCode)
	}
}
