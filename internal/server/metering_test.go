package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 用量口径：默认不设下游倍率；倍率超出范围返回 400。
func TestMeteringEndpoints(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	var v meteringView
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/metering", nil, ""), &v)
	if v.Settings.DownstreamRate != 0 {
		t.Fatalf("默认值：%+v", v)
	}
	for _, body := range []string{`{"downstream_rate":-1}`, `{"downstream_rate":101}`} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d", body, resp.StatusCode)
		}
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"downstream_rate":0.2}`), &v)
	if v.Settings.DownstreamRate != 0.2 {
		t.Fatalf("改倍率：%+v", v.Settings)
	}
}
