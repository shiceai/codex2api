package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/notify"
	"github.com/shiceai/codex2api/internal/relay"
)

// 换模型后的冷却：默认 24 小时，0～168，0 表示不冷却；告警写明账号、两个模型和处理，冷却期内同号同模型只报一次，
// 不冷却时按账号的限频。
func TestModelRerouteSettingsAndAlert(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	var sched struct {
		Settings schedulingView `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &sched)
	if sched.Settings.RerouteCooldownHours != 24 || svc.relay.Policy().RerouteCooldown != 24*time.Hour {
		t.Fatalf("default: %d", sched.Settings.RerouteCooldownHours)
	}
	for _, body := range []string{`{"reroute_cooldown_hours":169}`, `{"reroute_cooldown_hours":-1}`} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s should be rejected: %d", body, resp.StatusCode)
		}
	}
	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"reroute_cooldown_hours":0}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save: %d %s", resp.StatusCode, readBody(resp))
	}
	resp.Body.Close()
	if svc.relay.Policy().RerouteCooldown != 0 {
		t.Fatal("0 should turn the cooldown off")
	}

	id := importTestAccount(t, srv, "tok_reroute")
	at := time.Now()
	fields := func(m notify.Message) string {
		var b strings.Builder
		for _, f := range m.Fields {
			b.WriteString(f.Label + "=" + f.Value + ";")
		}
		return b.String()
	}
	m, ok := svc.relayEventMessage(t.Context(), relay.Event{Type: relay.EventModelRerouted, AccountID: id, Model: "gpt-5.5",
		Served: "gpt-5.2", Until: at.Add(24 * time.Hour), At: at})
	if text := fields(m); !ok || m.Event != notify.EventModelReroute || m.Title != "账号的请求被换成其他模型" || m.Throttle != 24*time.Hour ||
		!strings.Contains(text, "请求的模型=gpt-5.5;") || !strings.Contains(text, "上游实际用的=gpt-5.2;") || !strings.Contains(text, "冷却结束") {
		t.Fatalf("message: %+v %s", m, text)
	}
	other, _ := svc.relayEventMessage(t.Context(), relay.Event{Type: relay.EventModelRerouted, AccountID: id, Model: "gpt-5.4",
		Served: "gpt-5.2", At: at})
	if other.Key == m.Key || other.Throttle != accountThrottle || !strings.Contains(fields(other), "没设冷却") {
		t.Fatalf("without cooldown: %+v", other)
	}
}
