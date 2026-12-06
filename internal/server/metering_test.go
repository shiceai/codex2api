package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 用量口径：默认扣除 Kiro 系统提示、模拟提示缓存、不设下游倍率、credit 单价 0.02 美元；倍率、单价超出范围返回 400，只改一项时其余不变；
// 开着扣除时，请求过的模型会测出系统提示，随设置一起返回。
func TestMeteringEndpoints(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	var v meteringView
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/metering", nil, ""), &v)
	if !v.Settings.DeductSystemPrompt || !v.Settings.SimulateCache || v.Settings.DownstreamRate != 0 || v.Settings.CreditPrice != 0.02 ||
		len(v.Overheads) != 0 {
		t.Fatalf("默认值：%+v", v)
	}
	for _, body := range []string{`{"downstream_rate":-1}`, `{"downstream_rate":101}`, `{"credit_price":-0.01}`, `{"credit_price":101}`,
		`{"align_rate":-0.1}`, `{"align_rate":101}`} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d", body, resp.StatusCode)
		}
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"downstream_rate":0.2}`), &v)
	if !v.Settings.DeductSystemPrompt || v.Settings.DownstreamRate != 0.2 || v.Settings.CreditPrice != 0.02 {
		t.Fatalf("只改倍率：%+v", v.Settings)
	}
	// 对齐用自己的对齐倍率，和下游倍率无关；开关开着但没填对齐倍率时不对齐（不算设置出错）。
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"align_to_credit":true}`), &v)
	if !v.Settings.AlignToCredit || v.Settings.aligning() {
		t.Fatalf("没填对齐倍率时不对齐：%+v", v.Settings)
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"align_rate":0.1}`), &v)
	if !v.Settings.aligning() || v.Settings.AlignRate != 0.1 || v.Settings.DownstreamRate != 0.2 {
		t.Fatalf("填了对齐倍率后对齐，下游倍率不变：%+v", v.Settings)
	}

	readBody(doReq(t, srv, http.MethodPost, "/v1/messages", auth,
		`{"model":"claude-sonnet-4.5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
	deadline := time.Now().Add(5 * time.Second)
	for len(v.Overheads) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/metering", nil, ""), &v)
	}
	if len(v.Overheads) != 1 || v.Overheads[0].Model != "claude-sonnet-4.5" || v.Overheads[0].Tokens <= 0 {
		t.Fatalf("请求过的模型应测出系统提示：%+v", v.Overheads)
	}

	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/metering", nil, `{"deduct_system_prompt":false}`), &v)
	if v.Settings.DeductSystemPrompt || v.Settings.DownstreamRate != 0.2 || len(v.Overheads) != 1 {
		t.Fatalf("关掉扣除：%+v", v)
	}
}
