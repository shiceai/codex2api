package relay

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 没拿到上游响应的失败也记一条用量：状态码是返回给客户端的，账号是最后尝试的那个，详情里有原因。
func TestNoResponseFailuresRecorded(t *testing.T) {
	e := newEnv(t, "a")
	e.setCatalog("a", "m1")
	e.up.SetCatalog("a", "m1")
	gen := func(ctx context.Context, id, model string) {
		t.Helper()
		req := Request{Body: reqBody(model), Model: model, APIKeyID: 7, ClientIP: "10.0.0.1", UserAgent: "cli"}
		if _, err := e.relay.Generate(logx.WithRequestID(ctx, id), req); err == nil {
			t.Fatalf("%s: want error", id)
		}
	}

	// 模型不存在
	gen(context.Background(), "r-model", "nope")
	// 客户端在拿到结果前取消
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	gen(canceled, "r-canceled", "m1")
	// 唯一的账号连不上上游
	e.up.Script("a", mockupstream.DropConn)
	gen(context.Background(), "r-transport", "m1")
	// 唯一的账号在冷却：没有可用账号
	e.relay.pool.Cooldown(context.Background(), e.ids["a"], time.Now().Add(time.Minute), "rate_limit", "m1")
	gen(context.Background(), "r-busy", "m1")

	cases := []struct {
		id      string
		status  int
		kind    string
		account int64
	}{
		{"r-model", http.StatusNotFound, KindModelNotFound, 0},
		{"r-canceled", StatusClientClosed, KindCanceled, -1}, // 取消发生在选号前还是调用上游时都可能，账号不检查
		{"r-transport", http.StatusServiceUnavailable, KindTransport, e.ids["a"]},
		{"r-busy", http.StatusTooManyRequests, KindNoAccount, 0},
	}
	generic := errUnavailable(nil).Message // 回给客户端的通用说明，不该记进用量
	for _, c := range cases {
		rec, d := e.usageByRequest(c.id)
		if rec.StatusCode != c.status || d.Error == nil || d.Error.Kind != c.kind || rec.APIKeyID != 7 || rec.ClientIP != "10.0.0.1" ||
			(c.account >= 0 && rec.AccountID != c.account) {
			t.Errorf("%s: status %d account %d detail %+v", c.id, rec.StatusCode, rec.AccountID, d.Error)
		}
		if d.Error != nil && (d.Error.Message == "" || d.Error.Message == generic) {
			t.Errorf("%s: 失败说明应是真正的原因，实际 %q", c.id, d.Error.Message)
		}
	}
}

// 客户端在上游调用途中断开：不换号，不暂停账号，只记一次尝试，用量记 499。
func TestClientCancelMidCallStopsRetry(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	e.up.Script("a", mockupstream.StallStream) // 发一帧后挂住，非流式读响应体会一直等到请求取消
	ctx, cancel := context.WithCancel(logx.WithRequestID(context.Background(), "r-cancel-mid"))
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := e.relay.Generate(ctx, Request{Body: reqBody(standard), Model: standard})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回取消错误，实际 %v", err)
	}
	for _, k := range []string{"b", "c"} {
		if gen := e.gen(k); gen != 0 {
			t.Fatalf("取消后不应再用账号 %s：生成 %d 次", k, gen)
		}
	}
	if paused := e.relay.Paused(); len(paused) != 0 {
		t.Fatalf("客户端取消不应暂停账号：%v", paused)
	}
	rec, d := e.usageByRequest("r-cancel-mid")
	if rec.StatusCode != StatusClientClosed || d.Error == nil || d.Error.Kind != KindCanceled || rec.AccountID != e.ids["a"] {
		t.Fatalf("用量应记 499 取消、账号 a：status %d account %d error %+v", rec.StatusCode, rec.AccountID, d.Error)
	}
	if len(d.Attempts) != 1 || d.Attempts[0].Result != KindCanceled {
		t.Fatalf("应只有一次尝试且结果为取消：%+v", d.Attempts)
	}
}

// 每个失败分类都有来源（新加分类时要在 failureSources 里归类，适配特有的算上游），上游错误和本地错误不重叠。
func TestFailureSources(t *testing.T) {
	r := &Relay{upKinds: adapterKinds(&mockupstream.Adapter{})}
	kinds := []string{
		string(upstream.KindUnauthorized), string(upstream.KindTOSViolation),
		string(upstream.KindForbidden), string(upstream.KindQuotaExhausted),
		string(upstream.KindRateLimit), string(upstream.KindModelCapacity), string(upstream.KindServerError), string(upstream.KindClientError),
		KindNoAccount, KindModelNotFound, KindCanceled, KindTransport, KindProxy, KindKeyQuota, KindKeyConcurrency, KindKeyRate, KindModelNotAllowed,
		KindInvalidRequest, KindRequestTooLarge, KindInputTooLarge, KindPoolPaused, KindStreamIdle, string(mockupstream.KindUnsupported),
	}
	for _, k := range kinds {
		if r.FailureSource(k) == "" {
			t.Errorf("失败分类 %s 没有来源", k)
		}
	}
	if r.FailureSource("") != "" || r.FailureSource("nope") != "" {
		t.Fatal("不认识的分类不应有来源")
	}
	if r.FailureSource(string(mockupstream.KindUnsupported)) != SourceUpstream {
		t.Fatal("适配特有的分类应算上游")
	}
	up := r.FailureKinds(SourceUpstream)
	local := r.FailureKinds(SourceGateway, SourceNetwork, SourceClient)
	if len(up)+len(local) != len(kinds) {
		t.Fatalf("上游 %d + 本地 %d 应等于全部 %d", len(up), len(local), len(kinds))
	}
	for _, k := range up {
		if slices.Contains(local, k) {
			t.Fatalf("%s 同时在上游和本地里", k)
		}
	}
}
