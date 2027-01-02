package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// scriptedUpstream 让生成接口返回给定的状态和错误体（headers 是成对的响应头），其它接口（导入用的控制面）交给模拟上游。
func scriptedUpstream(status int, body string, headers ...string) (http.Handler, *atomic.Int32) {
	mock := mockupstream.NewServer()
	var calls atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isGenerate(r) {
			calls.Add(1)
			for i := 0; i+1 < len(headers); i += 2 {
				w.Header().Set(headers[i], headers[i+1])
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		mock.ServeHTTP(w, r)
	}), &calls
}

// 上游错误按分类改写后返回（OpenAI 的错误格式）：429 带 Retry-After；403 改成 503 且不带上游说明；400 保留说明。
func TestUpstreamErrorsRewritten(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		headers    []string
		wantStatus int
		wantHas    string
		leak       string // 不应出现在响应里的上游细节
		retryAfter bool
	}{
		{"额度耗尽", 429, `{"error":{"code":"usage_limit_reached","message":"You have reached the limit."}}`, []string{"Retry-After", "7200"},
			429, "rate_limit_error", "reached the limit", true},
		{"账号被封", 403, `{"error":{"code":"account_banned","message":"Your account is banned. We have locked your account."}}`, nil,
			503, "server_error", "locked your account", false},
		// 请求本身的问题带上上游的错误代码（客户端靠它处理），其余原文不转发。
		{"请求格式错误", 400, `{"error":{"code":"invalid_request","message":"Improperly formed request.","param":"SECRET_PARAM"}}`, nil,
			400, `"code":"invalid_request","message":"Improperly formed request."`, "SECRET_PARAM", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream, _ := scriptedUpstream(tc.status, tc.body, tc.headers...)
			svc, _ := newTestServiceWith(t, upstream)
			srv := httptest.NewServer(svc.Router())
			defer srv.Close()
			auth := importAndKey(t, srv)

			resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi"))
			body := readBody(resp)
			if resp.StatusCode != tc.wantStatus || !strings.Contains(body, tc.wantHas) || strings.Contains(body, tc.leak) {
				t.Fatalf("期望 %d 含 %q 且不含 %q，实际 %d %s", tc.wantStatus, tc.wantHas, tc.leak, resp.StatusCode, body)
			}
			if ra := resp.Header.Get("Retry-After"); tc.retryAfter {
				if secs, err := strconv.Atoi(ra); err != nil || secs < 7100 || secs > 7200 {
					t.Fatalf("Retry-After 应约为 7200 秒，实际 %q", ra)
				}
			} else if ra != "" {
				t.Fatalf("不应带 Retry-After，实际 %q", ra)
			}

			// 被停用的账号账号列表里能看到原因；额度耗尽时账号的全部模型冷却。
			var list struct {
				Accounts []accountView `json:"accounts"`
			}
			decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
			a := list.Accounts[0]
			switch tc.name {
			case "账号被封":
				if a.Status != store.StatusDisabled || a.DisabledReason != relay.ReasonSuspended {
					t.Fatalf("账号应被停用并带原因：%+v", a)
				}
			case "额度耗尽":
				var cooled []string
				for _, c := range a.Cooldowns {
					if c.Reason == "quota_exhausted" {
						cooled = append(cooled, c.Model)
					}
				}
				slices.Sort(cooled)
				want := slices.Clone(mockupstream.DefaultModels)
				slices.Sort(want)
				if !slices.Equal(cooled, want) {
					t.Fatalf("账号的全部模型都应冷却：%+v", a.Cooldowns)
				}
			}
		})
	}
}

// 调度设置：GET 返回当前值、默认值和套餐（带启用账号数）；PUT 校验范围、落库、立即生效，缺省字段保持原值；重启后从库加载。
func TestSchedulingSettings(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	var got struct {
		Settings schedulingView `json:"settings"`
		Defaults schedulingView `json:"defaults"`
		Plans    []planView     `json:"plans"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &got)
	if len(got.Plans) != 3 || !reflect.DeepEqual(got.Plans[2], planView{ID: "ultra", Name: "Mock Max", Group: "模拟", Codes: []string{"ultra"}, Concurrency: 10}) {
		t.Fatalf("应列出适配的套餐：%+v", got.Plans)
	}
	// 套餐带上号池里的启用账号数（模拟上游的账号默认是 pro）。
	importTestAccount(t, srv, "tok_plan")
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/scheduling", nil, ""), &got)
	if got.Plans[0].Accounts != 0 || got.Plans[1].ID != "pro" || got.Plans[1].Accounts != 1 {
		t.Fatalf("套餐的账号数不对：%+v", got.Plans)
	}
	if !reflect.DeepEqual(got.Settings, got.Defaults) || len(got.Defaults.ConcurrencyPlans) != 0 || got.Defaults.ConcurrencyPlans == nil ||
		got.Defaults.Concurrency != 5 ||
		got.Defaults.QuotaRefresh != 900 || got.Defaults.LowQuota != 10 || got.Defaults.Strategy != pool.StrategyRoundRobin ||
		got.Defaults.ResetWindow != pool.ResetWindowLong || got.Defaults.ResetToleranceMinutes != 0 ||
		!got.Defaults.TimezoneRewrite || got.Defaults.TimezoneDefault != "" || got.Defaults.ConnectRetries != 1 {
		t.Fatalf("未配置时应为默认值：%+v", got)
	}

	for _, bad := range []string{
		`{"concurrency":0}`,
		`{"concurrency":65}`,
		`{"concurrency_plans":{"pro":0}}`,
		`{"concurrency_plans":{"pro":65}}`,
		`{"concurrency_plans":{"":5}}`,
		`{"rate_limit_base":120,"rate_limit_max":60}`,
		`{"max_attempts":11}`,
		`{"connect_retries":-1}`,
		`{"connect_retries":4}`,
		`{"quota_refresh":60}`,
		`{"quota_refresh":7201}`,
		`{"low_quota":51}`,
		`{"strategy":"random"}`,
		`{"reset_window":"medium"}`,
		`{"reset_tolerance_minutes":-1}`,
		`{"reset_tolerance_minutes":1441}`,
		`{"timezone_default":"Local"}`,
		`{"timezone_default":"Asia/Nowhere"}`,
	} {
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, bad); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d %s", bad, resp.StatusCode, readBody(resp))
		}
	}

	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil,
		`{"concurrency":4,"server_error_cooldown":0,"quota_refresh":0,"low_quota":20,"strategy":"smart","timezone_default":"Asia/Tokyo",`+
			`"reset_window":"short","reset_tolerance_minutes":90,"connect_retries":0}`)
	decode(t, resp, &got)
	if got.Settings.Concurrency != 4 || len(got.Settings.ConcurrencyPlans) != 0 || got.Settings.ServerErrorCooldown != 0 || got.Settings.MaxAttempts != 3 {
		t.Fatalf("应只改给出的字段：%+v", got.Settings)
	}
	p := svc.relay.Policy()
	if !reflect.DeepEqual(p.Concurrency, pool.Concurrency{Plans: map[string]int{}, Other: 4}) || p.ServerErrorCooldown != 0 || p.QuotaRefresh != 0 || p.LowQuota != 0.2 || p.Strategy != pool.StrategySmart ||
		!p.TimezoneRewrite || p.TimezoneDefault != "Asia/Tokyo" || p.ConnectRetries != 0 ||
		p.ResetFirst != (pool.ResetFirst{Window: pool.ResetWindowShort, Tolerance: 90 * time.Minute}) {
		t.Fatalf("修改应立即生效：%+v", p)
	}

	// 新服务（相当于重启）从库加载。
	other, err := NewService(context.Background(), svc.cfg, st, svc.enc, svc.relay.Upstream())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	if p := other.relay.Policy(); p.Concurrency.Other != 4 || len(p.Concurrency.Plans) != 0 {
		t.Fatalf("重启后应从库加载：%+v", p)
	}

	// 按套餐设置：给出的整个替换（不和原来的合并），生效的上限叠在适配的默认值上，重启后照样生效。
	resp = doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"concurrency_plans":{"free":3,"ultra":16}}`)
	decode(t, resp, &got)
	resp = doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"concurrency_plans":{"ultra":12,"gone":9}}`)
	decode(t, resp, &got)
	want := pool.Concurrency{Plans: map[string]int{"free": 2, "pro": 5, "ultra": 12}, Other: 4}
	if !reflect.DeepEqual(got.Settings.ConcurrencyPlans, map[string]int{"ultra": 12, "gone": 9}) || !reflect.DeepEqual(svc.relay.ConcurrencyDefaults(), want) {
		t.Fatalf("按套餐设置：%+v %+v", got.Settings, svc.relay.ConcurrencyDefaults())
	}
	again, err := NewService(context.Background(), svc.cfg, st, svc.enc, svc.relay.Upstream())
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close(context.Background())
	if c := again.relay.ConcurrencyDefaults(); !reflect.DeepEqual(c, want) {
		t.Fatalf("重启后按套餐的上限应从库加载：%+v", c)
	}
}

// 升级前按三档存的并发上限：改过的带到那一档的各个套餐，没改过的（和当时的默认值相同）用套餐的新默认值；
// 统一的上限成为其他套餐的上限。
func TestSchedulingLegacyConcurrency(t *testing.T) {
	svc, st := newTestService(t)
	ctx := context.Background()
	if err := st.SetSetting(ctx, "scheduling", `{"concurrency_free":3,"concurrency_pro":5,"concurrency_ultra":20,"concurrency":5}`); err != nil {
		t.Fatal(err)
	}
	other, err := NewService(ctx, svc.cfg, st, svc.enc, svc.relay.Upstream())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(ctx)
	want := pool.Concurrency{Plans: map[string]int{"free": 3, "pro": 5, "ultra": 20}, Other: 5}
	if c := other.relay.ConcurrencyDefaults(); !reflect.DeepEqual(c, want) {
		t.Fatalf("升级前的三档应带到套餐：%+v", c)
	}
	if p := other.relay.Policy().Concurrency.Plans; !reflect.DeepEqual(p, map[string]int{"free": 3, "ultra": 20}) {
		t.Fatalf("只记改过的：%+v", p)
	}
}

// 会话粘性的方式：默认严格；升级前存的设置只有 sticky 开关时，开着的换成严格、关着的换成关闭；
// 保存时 sticky 跟着方式写，撤销升级后的旧版本照样能读；方式取值校验。
func TestSchedulingStickyMode(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	if p := svc.relay.Policy(); p.Sticky != relay.StickyStrict {
		t.Fatalf("默认应为严格：%q", p.Sticky)
	}
	for raw, want := range map[string]string{
		`{"sticky":false}`:                          relay.StickyOff,
		`{"sticky":true}`:                           relay.StickyStrict,
		`{"sticky":true,"sticky_mode":"preferred"}`: relay.StickyPreferred,
		`{"concurrency":4}`:                         relay.StickyStrict,
	} {
		if err := st.SetSetting(ctx, schedulingSetting.key, raw); err != nil {
			t.Fatal(err)
		}
		other, err := NewService(ctx, svc.cfg, st, svc.enc, svc.relay.Upstream())
		if err != nil {
			t.Fatal(err)
		}
		if p := other.relay.Policy(); p.Sticky != want {
			t.Errorf("%s 加载后应为 %q，实际 %q", raw, want, p.Sticky)
		}
		other.Close(ctx)
	}

	var got struct {
		Settings schedulingView `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"sticky_mode":"off"}`), &got)
	if got.Settings.StickyMode != relay.StickyOff || got.Settings.Sticky || svc.relay.Policy().Sticky != relay.StickyOff {
		t.Fatalf("关闭后 sticky 应为 false：%+v", got.Settings)
	}
	if raw, _, _ := st.GetSetting(ctx, schedulingSetting.key); !strings.Contains(raw, `"sticky":false`) || !strings.Contains(raw, `"sticky_mode":"off"`) {
		t.Fatalf("库里应同时写 sticky 和 sticky_mode：%s", raw)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/scheduling", nil, `{"sticky_mode":"always"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("不认识的方式应返回 400，实际 %d", resp.StatusCode)
	}
}

// 账号设置：单独设置并发上限，0 表示跟随全局；范围校验；账号不存在返回 404。
func TestAccountSettings(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)

	var list struct {
		Accounts            []accountView    `json:"accounts"`
		ConcurrencyDefaults pool.Concurrency `json:"concurrency_defaults"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/accounts", nil, ""), &list)
	wantDefaults := pool.Concurrency{Plans: map[string]int{"free": 2, "pro": 5, "ultra": 10}, Other: 5}
	if !reflect.DeepEqual(list.ConcurrencyDefaults, wantDefaults) || list.Accounts[0].MaxConcurrency != 0 || list.Accounts[0].Tier != "pro" {
		t.Fatalf("默认应跟随按套餐的默认值：%+v", list)
	}
	if limit := svc.relay.ConcurrencyLimit(list.Accounts[0].ID); limit != 5 {
		t.Fatalf("Mock Pro 账号应按它的默认值 5，实际 %d", limit)
	}
	id := strconv.FormatInt(list.Accounts[0].ID, 10)

	var updated struct {
		Account accountView `json:"account"`
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"max_concurrency":3}`), &updated)
	if updated.Account.MaxConcurrency != 3 {
		t.Fatalf("应设为 3：%+v", updated.Account)
	}
	if limit := svc.relay.ConcurrencyLimit(list.Accounts[0].ID); limit != 3 {
		t.Fatalf("号池应已按新设置生效，实际 %d", limit)
	}
	for path, want := range map[string]int{
		"/api/admin/accounts/" + id + "/settings": http.StatusBadRequest,
		"/api/admin/accounts/999/settings":        http.StatusNotFound,
	} {
		body := `{"max_concurrency":65}`
		if want == http.StatusNotFound {
			body = `{"max_concurrency":2}`
		}
		if resp := doReq(t, srv, http.MethodPut, path, nil, body); resp.StatusCode != want {
			t.Fatalf("%s 应返回 %d，实际 %d", path, want, resp.StatusCode)
		}
	}
	decode(t, doReq(t, srv, http.MethodPut, "/api/admin/accounts/"+id+"/settings", nil, `{"max_concurrency":0}`), &updated)
	if updated.Account.MaxConcurrency != 0 || svc.relay.ConcurrencyLimit(list.Accounts[0].ID) != 5 {
		t.Fatalf("设回 0 应跟随全局：%+v", updated.Account)
	}
}

// streamUpstream 让生成接口先回 response.created 和一个正文事件，再按 then 处理（挂住、断开或推错误事件），
// 其它接口交给模拟上游。
func streamUpstream(then func(w http.ResponseWriter, r *http.Request)) http.Handler {
	mock := mockupstream.NewServer()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isGenerate(r) {
			mock.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"))
		w.(http.Flusher).Flush()
		then(w, r)
	})
}

// streamBody 是流式的 Responses 请求体。
func streamBody() string {
	return strings.Replace(responsesBody("hi"), `"input"`, `"stream":true,"input"`, 1)
}

// 流式中途上游不再发数据：断开后客户端在已收到的内容后面收到一个 response.failed 事件。
func TestStreamIdleSendsErrorEvent(t *testing.T) {
	svc, _ := newTestServiceWith(t, streamUpstream(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	p := svc.relay.Policy()
	p.StreamIdleTimeout = 200 * time.Millisecond
	svc.relay.SetPolicy(p)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, streamBody())
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "partial") ||
		!strings.Contains(body, "event: response.failed") || !strings.Contains(body, "upstream stream idle timeout") || !strings.Contains(body, `"id":"resp_1"`) ||
		!strings.HasSuffix(body, "\n\n") {
		t.Fatalf("stream: %d %q", resp.StatusCode, body)
	}
}

// 流式中途上游断开连接：客户端在已收到的内容后面收到 response.failed 事件，不再把截断的回复当成正常结束。
func TestStreamUpstreamDropSendsErrorEvent(t *testing.T) {
	svc, _ := newTestServiceWith(t, streamUpstream(func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	}))
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, streamBody())
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "partial") || !strings.Contains(body, "event: response.failed") ||
		!strings.Contains(body, `"code":"server_error"`) || !strings.Contains(body, "upstream connection lost mid-stream") || !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("stream: %d %q", resp.StatusCode, body)
	}
}

// 客户端在输出中途断开：上游请求随之取消，用量记成客户端取消（499），不记成成功。
func TestStreamClientLeftRecordsCanceled(t *testing.T) {
	svc, st := newTestServiceWith(t, streamUpstream(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, streamBody())
	var got []byte
	buf := make([]byte, 4096)
	for !strings.Contains(string(got), "partial") {
		n, err := resp.Body.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("断开前应收到第一段内容：%q %v", got, err)
		}
	}
	resp.Body.Close()

	for i := 0; ; i++ {
		recs, _ := st.RecentUsage(context.Background(), 10)
		if len(recs) > 0 && recs[0].APIKeyID > 0 {
			r := recs[0]
			if r.StatusCode != relay.StatusClientClosed || r.TotalTokens != 0 || !strings.Contains(string(r.Detail), `"kind":"canceled"`) ||
				!strings.Contains(string(r.Detail), "输出中途断开") {
				t.Fatalf("客户端中途断开应记成取消：%+v %s", r, r.Detail)
			}
			return
		}
		if i == 100 {
			t.Fatal("没等到用量记录")
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// 上游说请求本身有问题（如上下文超长、内容被拦）：回给客户端的错误带上游的错误代码和说明，客户端按它处理；账号不冷却。
// 还没输出时是 400 的错误体，流式中途是补发的 response.failed、Chat 的错误块。
func TestUpstreamClientErrorKeepsCode(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	up.Script(testToken, mockupstream.BadRequest)
	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi"))
	var e struct {
		Error struct{ Message, Type, Code string } `json:"error"`
	}
	decode(t, resp, &e)
	if resp.StatusCode != http.StatusBadRequest || e.Error.Code != "invalid_request" || e.Error.Type != "invalid_request_error" ||
		e.Error.Message != "Improperly formed request." {
		t.Fatalf("还没输出时：%d %+v", resp.StatusCode, e.Error)
	}

	svc2, _ := newTestServiceWith(t, streamUpstream(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"code\":\"invalid_request\",\"message\":\"The request was rejected.\"}\n\n"))
	}))
	srv2 := httptest.NewServer(svc2.Router())
	defer srv2.Close()
	auth2 := importAndKey(t, srv2)
	resp = doReq(t, srv2, http.MethodPost, "/v1/responses", auth2, streamBody())
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "event: response.failed") ||
		!strings.Contains(body, `"code":"invalid_request"`) || !strings.Contains(body, "The request was rejected.") {
		t.Fatalf("Responses 流式中途：%d %q", resp.StatusCode, body)
	}
	resp = doReq(t, srv2, http.MethodPost, "/v1/chat/completions", auth2, `{"model":"mock-max","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if body := readBody(resp); !strings.Contains(body, `"code":"invalid_request"`) || !strings.Contains(body, "The request was rejected.") {
		t.Fatalf("Chat 流式中途：%q", body)
	}
	for id, cds := range svc2.relay.Cooldowns() {
		if len(cds) > 0 {
			t.Fatalf("请求本身的问题不该冷却账号 %d：%+v", id, cds)
		}
	}
}

// 流式中途上游推来错误事件：客户端在已收到的内容后面收到改写过的 response.failed 事件，不带上游原文。
func TestStreamErrorFrameSendsErrorEvent(t *testing.T) {
	svc, _ := newTestServiceWith(t, streamUpstream(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"backend shard 42 failed\"}\n\n"))
	}))
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, streamBody())
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "partial") || strings.Contains(body, "shard 42") ||
		!strings.Contains(body, "event: response.failed") || !strings.Contains(body, `"code":"server_error"`) || !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("stream: %d %q", resp.StatusCode, body)
	}
}
