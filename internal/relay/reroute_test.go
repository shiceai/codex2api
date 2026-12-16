package relay

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
)

// 上游报的实际模型和请求的不同：当次照常返回，用量记实际模型，账号的这个模型冷却（之后由别的账号服务），发事件。
// 报的和请求的只差大小写时不算。上游删掉的推理按原因记进详情。
func TestModelRerouted(t *testing.T) {
	e := newEnv(t, "a", "b")
	events := e.collectEvents()
	e.up.SetServedModel("a", "gpt-5.2")
	e.up.SetServedModel("b", strings.ToUpper(standard))
	e.up.SetReasoningRemoved("b", "model_mismatch", "model_mismatch", "turn_boundary")

	byA, byB := "", ""
	for i := range 4 {
		id := "req-" + string(rune('0'+i))
		status, _, key, err := e.generateReq(logx.WithRequestID(context.Background(), id), Request{Body: reqBody(standard), Model: standard})
		if err != nil || status != http.StatusOK {
			t.Fatalf("request %d: %d %v", i, status, err)
		}
		switch {
		case key == "a" && byA == "":
			byA = id
		case key == "a":
			t.Fatal("account a should be cooling down after the reroute")
		case byB == "":
			byB = id
		}
	}
	if byA == "" || byB == "" {
		t.Fatalf("both accounts should have served: a=%q b=%q", byA, byB)
	}
	cds := e.relay.Cooldowns()[e.ids["a"]]
	if len(cds) != 1 || cds[0].Model != standard || cds[0].Reason != KindModelRerouted || time.Until(cds[0].Until) < 23*time.Hour {
		t.Fatalf("cooldown of a: %+v", cds)
	}
	if cds := e.relay.Cooldowns()[e.ids["b"]]; len(cds) != 0 {
		t.Fatalf("b only differs in case, should not cool down: %+v", cds)
	}
	got := events.of(EventModelRerouted)
	if len(got) != 1 || got[0].AccountID != e.ids["a"] || got[0].Model != standard || got[0].Served != "gpt-5.2" || got[0].Until.IsZero() {
		t.Fatalf("events: %+v", got)
	}

	recA, dA := e.usageByRequest(byA)
	if recA.UpstreamModel != "gpt-5.2" || recA.ResolvedModel != standard {
		t.Fatalf("usage of a: upstream %q resolved %q", recA.UpstreamModel, recA.ResolvedModel)
	}
	if dA.Request != nil {
		t.Fatalf("no reasoning removed, no request summary: %+v", dA.Request)
	}
	recB, d := e.usageByRequest(byB)
	if recB.UpstreamModel != strings.ToUpper(standard) || len(d.ReasoningRemoved) != 2 || d.ReasoningRemoved["model_mismatch"] != 2 ||
		d.ReasoningRemoved["turn_boundary"] != 1 {
		t.Fatalf("usage of b: upstream %q removed %+v", recB.UpstreamModel, d.ReasoningRemoved)
	}
	// 删了推理的请求记结构摘要，排查推理为什么没用上。
	if d.Request == nil || d.Request.Turns != 1 || d.Request.Items["message"] != 1 || d.Request.Bytes <= 0 {
		t.Fatalf("usage of b: request summary %+v", d.Request)
	}
}

// 冷却设成 0：只记录和发事件，账号照常服务。
func TestModelReroutedNoCooldown(t *testing.T) {
	e := newEnv(t, "a")
	events := e.collectEvents()
	p := e.relay.Policy()
	p.RerouteCooldown = 0
	e.relay.SetPolicy(p)
	e.up.SetServedModel("a", "gpt-5.2")
	for i := range 2 {
		if status, _, _, err := e.generate(standard, i == 1); err != nil || status != http.StatusOK {
			t.Fatalf("request %d: %d %v", i, status, err)
		}
	}
	if cds := e.relay.Cooldowns()[e.ids["a"]]; len(cds) != 0 {
		t.Fatalf("no cooldown expected: %+v", cds)
	}
	if got := events.of(EventModelRerouted); len(got) != 2 || !got[0].Until.IsZero() {
		t.Fatalf("events: %+v", got)
	}
}
