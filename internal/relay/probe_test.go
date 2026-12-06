package relay

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/kiro"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

func TestProbe(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "a", "b", "c")
	for _, k := range []string{"a", "b", "c"} {
		e.setCatalog(k, "m1", "m2")
	}
	probe := func(key, model string) ProbeResult {
		t.Helper()
		res, err := e.relay.Probe(logx.WithRequestID(ctx, "probe-"+key+"-"+model), e.ids[key], model, Request{ClientIP: "10.0.0.9", UserAgent: "admin-ui"})
		if err != nil {
			t.Fatalf("probe %s: %v", key, err)
		}
		return res
	}
	status := func(key string) (string, string) {
		a, err := e.store.GetAccount(ctx, e.enc, e.ids[key])
		if err != nil {
			t.Fatal(err)
		}
		return a.Status, a.DisabledReason
	}

	// 成功：回复正文，请求的是指定的模型。
	res := probe("a", "m1")
	if !res.OK || res.Status != http.StatusOK || res.Reply != "Hello from a (m1)." || res.Model != "m1" {
		t.Fatalf("ok probe: %+v", res)
	}
	if !strings.Contains(e.up.LastHeader("a").Get("Authorization"), "Bearer a") {
		t.Fatal("应用账号 a 的 Key")
	}

	// 模型不在目录里、账号不存在。
	if _, err := e.relay.Probe(ctx, e.ids["a"], "nope", Request{}); !errors.Is(err, ErrProbeModel) {
		t.Fatalf("unknown model: %v", err)
	}
	if _, err := e.relay.Probe(ctx, 999, "m1", Request{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown account: %v", err)
	}

	// 限流：和正常请求一样冷却。
	e.up.Script("a", mockupstream.Capacity)
	res = probe("a", "m2")
	if res.OK || res.Kind != string(kiro.KindModelCapacity) || res.CooldownMs <= 0 {
		t.Fatalf("429 probe: %+v", res)
	}
	cooled := false
	for _, c := range e.relay.Cooldowns()[e.ids["a"]] {
		cooled = cooled || c.Model == "m2"
	}
	if !cooled {
		t.Fatal("want m2 cooling after probe 429")
	}

	// 账号被停用：停用账号。
	e.up.Script("b", mockupstream.Suspended)
	res = probe("b", "m1")
	if res.OK || res.Disabled != ReasonSuspended {
		t.Fatalf("suspended probe: %+v", res)
	}
	if s, reason := status("b"); s != store.StatusDisabled || reason != ReasonSuspended {
		t.Fatalf("b status: %s %q", s, reason)
	}
	// 停用的账号也能检测，通过后不自动启用。
	res = probe("b", "m1")
	if !res.OK {
		t.Fatalf("disabled account probe: %+v", res)
	}
	if s, _ := status("b"); s != store.StatusDisabled {
		t.Fatalf("b re-enabled by probe: %s", s)
	}

	// Key 无效：停用账号。
	e.up.Script("c", mockupstream.InvalidKey)
	res = probe("c", "m1")
	if res.OK || res.Kind != string(kiro.KindUnauthorized) || res.Disabled != ReasonInvalidKey {
		t.Fatalf("invalid key probe: %+v", res)
	}
	if s, _ := status("c"); s != store.StatusDisabled {
		t.Fatalf("c status: %s", s)
	}

	// 用量：检测和正常请求一样记一条（API Key 为 ProbeKeyID，调用方是管理端），不记并发占用。
	rec, d := e.usageByRequest("probe-a-m1")
	if rec.APIKeyID != ProbeKeyID || rec.AccountID != e.ids["a"] || rec.StatusCode != http.StatusOK || rec.Stream ||
		rec.ClientIP != "10.0.0.9" || rec.UserAgent != "admin-ui" || rec.TotalTokens == 0 || rec.Credits == nil {
		t.Fatalf("probe success usage: %+v", rec)
	}
	if d.Slot != nil || len(d.Attempts) != 1 || d.Attempts[0].Result != "success" {
		t.Fatalf("probe success detail: %+v", d)
	}
	rec, d = e.usageByRequest("probe-a-m2")
	if rec.StatusCode != http.StatusTooManyRequests || d.Error == nil || d.Error.Kind != string(kiro.KindModelCapacity) ||
		len(d.Attempts) != 1 || d.Attempts[0].CooldownMs <= 0 {
		t.Fatalf("probe 429 usage: %+v %+v", rec, d)
	}
}
