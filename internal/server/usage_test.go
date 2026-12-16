package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/relay"
	"github.com/shiceai/codex2api/internal/store"
)

// 用量汇总和日志接口：经网关产生记录后按条件查询，非法参数返回 400。
func TestUsageEndpoints(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	for _, body := range []string{
		`{"model":"mock-standard","input":"hi"}`,
		`{"model":"mock-standard","stream":true,"input":"hi"}`,
		`{"model":"mock-max-20261001","reasoning":{"effort":"high"},"input":"hi"}`,
	} {
		readBody(doReq(t, srv, http.MethodPost, "/v1/responses", auth, body))
	}
	// 用量异步写入，关掉服务等它写完。
	if err := svc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	type logRecord struct {
		RequestID     string `json:"request_id"`
		RequestModel  string `json:"request_model"`
		ResolvedModel string `json:"resolved_model"`
		Reasoning     string `json:"reasoning"`
		AccountID     int64  `json:"account_id"`
		AccountEmail  string `json:"account_email"`
		APIKeyID      int64  `json:"api_key_id"`
		APIKeyName    string `json:"api_key_name"`
		Stream        bool   `json:"stream"`
		TotalTokens   int64  `json:"total_tokens"`
		FirstTokenMs  *int64 `json:"first_token_ms"`
	}
	var logs struct {
		Records []logRecord `json:"records"`
		Total   int64       `json:"total"`
	}

	// 全部记录：流式、非流式都有首字延迟（上游开始响应）；带日期后缀的模型记录解析后的模型和推理强度。
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs", nil, ""), &logs)
	if logs.Total != 3 {
		t.Fatalf("应有 3 条记录：%+v", logs)
	}
	var streamRec, syncRec logRecord
	for _, r := range logs.Records {
		if r.Stream {
			streamRec = r
		} else if r.RequestModel == "mock-max-20261001" {
			syncRec = r
		}
	}
	if streamRec.FirstTokenMs == nil || *streamRec.FirstTokenMs < 0 || streamRec.TotalTokens != 37 {
		t.Fatalf("流式记录应有首字延迟和用量：%+v", streamRec)
	}
	if syncRec.FirstTokenMs == nil || syncRec.ResolvedModel != "mock-max" || syncRec.Reasoning != "high" {
		t.Fatalf("非流式记录应有首字延迟、记录解析后的模型和推理强度：%+v", syncRec)
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?model=mock-standard&stream=sync", nil, ""), &logs)
	if logs.Total != 1 || len(logs.Records) != 1 || logs.Records[0].Stream ||
		logs.Records[0].AccountEmail != testToken+"@example.com" || logs.Records[0].APIKeyName != "test" {
		t.Fatalf("按模型和类型筛选不对：%+v", logs)
	}
	reqID := logs.Records[0].RequestID
	path := fmt.Sprintf("/api/admin/usage/logs?request_id=%s&account_id=%d&api_key_id=%d&status=success",
		reqID, logs.Records[0].AccountID, logs.Records[0].APIKeyID)
	decode(t, doReq(t, srv, http.MethodGet, path, nil, ""), &logs)
	if logs.Total != 1 || logs.Records[0].RequestID != reqID {
		t.Fatalf("按请求 ID、账号、Key 筛选不对：%+v", logs)
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?status=error", nil, ""), &logs)
	if logs.Total != 0 || len(logs.Records) != 0 {
		t.Fatalf("没有错误记录时应为空：%+v", logs)
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?limit=2&offset=2", nil, ""), &logs)
	if logs.Total != 3 || len(logs.Records) != 1 {
		t.Fatalf("分页不对：%+v", logs)
	}

	for _, q := range []string{"status=bad", "stream=bad", "account_id=x", "since=x", "until=x"} {
		resp := doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?"+q, nil, "")
		readBody(resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s 应返回 400，实际 %d", q, resp.StatusCode)
		}
	}
	// 搜索候选：出现过的请求模型（客户端填的名字），按请求数从多到少；起点之后没有记录时为空。
	var models struct {
		Models []usageModelView `json:"models"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/models", nil, ""), &models)
	if len(models.Models) != 2 || models.Models[0] != (usageModelView{Model: "mock-standard", Requests: 2}) ||
		models.Models[1] != (usageModelView{Model: "mock-max-20261001", Requests: 1}) {
		t.Fatalf("请求模型候选不对：%+v", models)
	}
	future := fmt.Sprintf("/api/admin/usage/models?since=%d", time.Now().Add(time.Hour).UnixMilli())
	decode(t, doReq(t, srv, http.MethodGet, future, nil, ""), &models)
	if len(models.Models) != 0 {
		t.Fatalf("起点之后没有记录时应为空：%+v", models)
	}
}

// 概览：趋势固定 24 个连续小时、最后一个是当前小时；超出范围的记录不计入，各小时请求数之和等于近 24 小时请求数。
func TestOverviewHourly(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	now := time.Now().UnixMilli()
	if err := st.InsertUsage(context.Background(),
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 200, TotalTokens: 7, CreatedAt: now},
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 500, CreatedAt: now},
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 200, TotalTokens: 9, CreatedAt: now - 30*3600_000},
	); err != nil {
		t.Fatal(err)
	}
	var ov struct {
		Today  store.UsageSummary   `json:"today"`
		Hourly []*store.HourlyUsage `json:"hourly"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/overview", nil, ""), &ov)
	if len(ov.Hourly) != 24 {
		t.Fatalf("应有 24 个小时，实际 %d", len(ov.Hourly))
	}
	// 按起点找记录所在的小时，不假定它是最后一个：写入和查询之间可能刚好跨过整点。
	hour := now / 3600_000 * 3600_000
	var cur *store.HourlyUsage
	for _, h := range ov.Hourly {
		if h.Start == hour {
			cur = h
		}
	}
	if cur == nil || cur.Requests != 2 || cur.Errors != 1 || cur.TotalTokens != 7 {
		t.Fatalf("记录所在小时不对：%+v", cur)
	}
	if last := ov.Hourly[23].Start; last < hour || last > hour+3600_000 {
		t.Fatalf("最后一个应是当前小时，实际起点 %d，记录所在小时 %d", last, hour)
	}
	var sum int64
	for i, h := range ov.Hourly {
		if i > 0 && h.Start-ov.Hourly[i-1].Start != 3600_000 {
			t.Fatalf("小时不连续：%d → %d", ov.Hourly[i-1].Start, h.Start)
		}
		sum += h.Requests
	}
	if sum != 2 || ov.Today.Requests != 2 {
		t.Fatalf("超出 24 小时的记录不应计入：趋势合计 %d，近 24 小时请求 %d", sum, ov.Today.Requests)
	}
}

// 概览按传入的起点（管理端传本地今天零点）统计：起点之前的不算，趋势从起点起 24 个小时；起点不合法返回 400。
func TestOverviewSince(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	now := time.Now()
	// 起点故意不在整点（+5:30 时区的本地零点就是这样），也不能晚于现在。
	since := now.Add(-90 * time.Minute).UnixMilli()
	if err := st.InsertUsage(context.Background(),
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 200, TotalTokens: 5, CreatedAt: since},
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 200, TotalTokens: 5, CreatedAt: now.UnixMilli()},
		&store.UsageRecord{RequestModel: "m", APIKeyID: 1, StatusCode: 200, TotalTokens: 5, CreatedAt: since - 1},
	); err != nil {
		t.Fatal(err)
	}
	var ov struct {
		Today  store.UsageSummary   `json:"today"`
		Hourly []*store.HourlyUsage `json:"hourly"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/overview?since="+strconv.FormatInt(since, 10), nil, ""), &ov)
	if ov.Today.Requests != 2 {
		t.Fatalf("起点之前的记录不应计入，实际 %d", ov.Today.Requests)
	}
	if len(ov.Hourly) != 24 || ov.Hourly[0].Start != since || ov.Hourly[0].Requests != 1 {
		t.Fatalf("趋势应从起点起 24 个小时：%d 个，第一个 %+v", len(ov.Hourly), ov.Hourly[0])
	}

	for _, bad := range []string{"abc", strconv.FormatInt(now.Add(time.Hour).UnixMilli(), 10), strconv.FormatInt(now.Add(-49*time.Hour).UnixMilli(), 10)} {
		if resp := doReq(t, srv, http.MethodGet, "/api/admin/overview?since="+bad, nil, ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("since=%s 应返回 400，实际 %d", bad, resp.StatusCode)
		}
	}
}

// 用量记客户端 IP 和 UA；单条详情接口返回详情，不存在的返回 404。
func TestUsageLogDetail(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)
	auth["User-Agent"] = "detail-test/2.0"
	readBody(doReq(t, srv, http.MethodPost, "/v1/responses", auth, responsesBody("hi")))
	if err := svc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	var logs struct {
		Records []struct {
			ID        int64  `json:"id"`
			ClientIP  string `json:"client_ip"`
			UserAgent string `json:"user_agent"`
		} `json:"records"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs", nil, ""), &logs)
	if len(logs.Records) != 1 || logs.Records[0].ClientIP != "127.0.0.1" || logs.Records[0].UserAgent != "detail-test/2.0" {
		t.Fatalf("应记客户端 IP 和 UA：%+v", logs.Records)
	}
	var one struct {
		Record struct {
			ID     int64             `json:"id"`
			Detail store.UsageDetail `json:"detail"`
		} `json:"record"`
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs/%d", logs.Records[0].ID), nil, ""), &one)
	if one.Record.ID != logs.Records[0].ID || len(one.Record.Detail.Attempts) != 1 || one.Record.Detail.Timings == nil {
		t.Fatalf("详情接口应返回完整详情：%+v", one.Record)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/usage/logs/99999", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("不存在的记录应返回 404，实际 %d", resp.StatusCode)
	}
}

// 失败来源：用量记录带 source（上游、网关、网络、客户端），按上游错误、本地错误筛选；成功和没有分类的老记录不带来源、
// 也不在这两档里。
func TestUsageFailureSource(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	now := time.Now().UnixMilli()
	rec := func(status int, kind string) *store.UsageRecord {
		r := &store.UsageRecord{RequestID: fmt.Sprintf("r-%d-%s", status, kind), RequestModel: "m", StatusCode: status, CreatedAt: now}
		if kind != "" {
			r.Detail = json.RawMessage(fmt.Sprintf(`{"error":{"kind":%q}}`, kind))
		}
		return r
	}
	if err := st.InsertUsage(context.Background(),
		rec(200, ""), rec(429, "rate_limit"), rec(429, "quota_exhausted"), rec(400, "invalid_request"),
		rec(503, "transport"), rec(499, "canceled"), rec(500, ""), rec(400, "mock_unsupported")); err != nil {
		t.Fatal(err)
	}
	type logs struct {
		Records []struct {
			RequestID string `json:"request_id"`
			Source    string `json:"source"`
		} `json:"records"`
		Total int64 `json:"total"`
	}
	sources := func(status string) map[string]string {
		var l logs
		decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?status="+status, nil, ""), &l)
		out := map[string]string{}
		for _, r := range l.Records {
			out[r.RequestID] = r.Source
		}
		return out
	}
	all := sources("")
	want := map[string]string{
		"r-200-": "", "r-429-rate_limit": "upstream", "r-429-quota_exhausted": "upstream", "r-400-invalid_request": "gateway",
		"r-503-transport": "network", "r-499-canceled": "client", "r-500-": "", "r-400-mock_unsupported": "upstream",
	}
	for id, src := range want {
		if got, ok := all[id]; !ok || got != src {
			t.Fatalf("%s 的来源应为 %q，实际 %q（%v）", id, src, got, all)
		}
	}
	if up := sources("upstream"); len(up) != 3 || up["r-429-rate_limit"] != "upstream" || up["r-400-mock_unsupported"] != "upstream" {
		t.Fatalf("上游错误：%v", up)
	}
	if local := sources("local"); len(local) != 3 || local["r-400-invalid_request"] != "gateway" || local["r-499-canceled"] != "client" {
		t.Fatalf("本地错误：%v", local)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?status=weird", nil, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("不认识的状态应返回 400：%d", resp.StatusCode)
	}
}

// 用量页的统计卡片：合计跟着筛选条件走（和记录列表一致），累计是全部用量、不随筛选变化。
func TestUsageSummary(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	day := (24 * time.Hour).Milliseconds()
	ms := func(v int64) *int64 { return &v }
	if err := st.InsertUsage(ctx,
		&store.UsageRecord{RequestModel: "m1", APIKeyID: 1, StatusCode: 200, PromptTokens: 100, OutputTokens: 20, CachedTokens: ms(40), TotalTokens: 120,
			CostNanos: ms(1000), Stream: true, CreatedAt: now - 1000},
		&store.UsageRecord{RequestModel: "m1", APIKeyID: 1, StatusCode: 429, CreatedAt: now - 2000},
		&store.UsageRecord{RequestModel: "m2", APIKeyID: 1, StatusCode: 200, PromptTokens: 10, OutputTokens: 5, TotalTokens: 15, CreatedAt: now - 3000},
		&store.UsageRecord{RequestModel: "m1", APIKeyID: 1, StatusCode: 200, TotalTokens: 7, CostNanos: ms(70), CreatedAt: now - day - 1000}, // 昨天
		// 降智检测：用量页的合计照列表算，全部用量的累计不算。
		&store.UsageRecord{RequestModel: "m3", APIKeyID: -1, StatusCode: 200, TotalTokens: 900, CreatedAt: now - 10*day},
	); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Summary store.UsageSummary `json:"summary"`
		Totals  store.UsageTotals  `json:"totals"`
	}
	since := now - time.Hour.Milliseconds()
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/summary?since=%d", since), nil, ""), &v)
	if s := v.Summary; s.Requests != 3 || s.Successes != 2 || s.PromptTokens != 110 || s.OutputTokens != 25 || s.CachedTokens != 40 ||
		s.TotalTokens != 135 || s.CostNanos != 1000 || s.Unpriced != 1 {
		t.Fatalf("summary = %+v", s)
	}
	if v.Totals.Requests != 4 || v.Totals.TotalTokens != 142 || v.Totals.Since != now-day-1000 {
		t.Fatalf("totals = %+v", v.Totals)
	}
	// 筛选：模型、类型、时间段（昨天）；累计不变。
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/summary?since=%d&model=m1&stream=stream", since), nil, ""), &v)
	if v.Summary.Requests != 1 || v.Summary.TotalTokens != 120 || v.Totals.Requests != 4 {
		t.Fatalf("filtered = %+v %+v", v.Summary, v.Totals)
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/summary?since=%d&until=%d", now-2*day, since), nil, ""), &v)
	if v.Summary.Requests != 1 || v.Summary.CostNanos != 70 {
		t.Fatalf("yesterday = %+v", v.Summary)
	}
	if resp := doReq(t, srv, http.MethodGet, "/api/admin/usage/summary?status=bad", nil, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad status: %d", resp.StatusCode)
	}
}

// 降智检测的用量记在 Key -1 下：按 Key 筛选能列出来，详情带上对应的答题记录；概览不算它。
func TestUsageQuizKey(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	importAndKey(t, srv)
	ctx := context.Background()
	accs, err := st.ListAccounts(ctx, svc.enc)
	if err != nil || len(accs) != 1 {
		t.Fatalf("accounts: %v %v", accs, err)
	}
	acc := accs[0].ID
	now := time.Now().UnixMilli()
	if err := st.InsertUsage(ctx,
		&store.UsageRecord{RequestID: "client", APIKeyID: 1, AccountID: acc, RequestModel: "m", StatusCode: 200, TotalTokens: 10, CreatedAt: now - 3},
		&store.UsageRecord{RequestID: "quiz", APIKeyID: relay.QuizKeyID, AccountID: acc, RequestModel: "m", StatusCode: 200, TotalTokens: 500, CreatedAt: now - 2},
		&store.UsageRecord{RequestID: "quiz-old", APIKeyID: relay.QuizKeyID, AccountID: acc, RequestModel: "m", StatusCode: 200, CreatedAt: now - 1},
	); err != nil {
		t.Fatal(err)
	}
	if err := st.AddQuizResult(ctx, &store.QuizResult{AccountID: acc, BatchID: 1, Question: "candy", QuestionName: "糖果题",
		Expected: "21", Answer: "21", Model: "m", Outcome: store.QuizCorrect, ReasoningTokens: 800, RequestID: "quiz"}); err != nil {
		t.Fatal(err)
	}

	var logs struct {
		Records []struct {
			ID        int64  `json:"id"`
			RequestID string `json:"request_id"`
		} `json:"records"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/logs?api_key_id=-1", nil, ""), &logs)
	ids := map[string]int64{}
	for _, r := range logs.Records {
		ids[r.RequestID] = r.ID
	}
	if len(logs.Records) != 2 || ids["quiz"] == 0 || ids["quiz-old"] == 0 {
		t.Fatalf("按 Key -1 筛选：%+v", logs.Records)
	}
	var sum struct {
		Summary store.UsageSummary `json:"summary"`
		Totals  store.UsageTotals  `json:"totals"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/usage/summary?api_key_id=-1", nil, ""), &sum)
	if sum.Summary.Requests != 2 || sum.Summary.TotalTokens != 500 || sum.Totals.Requests != 1 || sum.Totals.TotalTokens != 10 {
		t.Fatalf("合计照筛选算、累计只算客户端：%+v %+v", sum.Summary, sum.Totals)
	}

	var one struct {
		Quiz *store.QuizResult `json:"quiz"`
	}
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs/%d", ids["quiz"]), nil, ""), &one)
	if one.Quiz == nil || one.Quiz.Question != "candy" || one.Quiz.Outcome != store.QuizCorrect || one.Quiz.ReasoningTokens != 800 {
		t.Fatalf("详情应带答题记录：%+v", one.Quiz)
	}
	one.Quiz = nil
	decode(t, doReq(t, srv, http.MethodGet, fmt.Sprintf("/api/admin/usage/logs/%d", ids["quiz-old"]), nil, ""), &one)
	if one.Quiz != nil {
		t.Fatalf("答题记录已清掉的不带：%+v", one.Quiz)
	}

	var ov struct {
		Today     store.UsageSummary `json:"today"`
		ByAccount []struct {
			Requests int64 `json:"requests"`
		} `json:"by_account"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/overview", nil, ""), &ov)
	if ov.Today.Requests != 1 || ov.Today.TotalTokens != 10 || len(ov.ByAccount) != 1 || ov.ByAccount[0].Requests != 1 {
		t.Fatalf("概览不应算降智检测：%+v %+v", ov.Today, ov.ByAccount)
	}
}
