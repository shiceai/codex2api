package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/store"
)

// waitUsage 等用量记录异步落库，返回按 id 倒序的前 n 条。
func waitUsage(t *testing.T, st *store.Store, n int) []*store.UsageLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		logs, _, err := st.UsageLogs(context.Background(), store.UsageFilter{}, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) >= n {
			return logs
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d usage records, got %d", n, len(logs))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func usageDetailCost(t *testing.T, l *store.UsageLog) *store.UsageCost {
	t.Helper()
	var d store.UsageDetail
	if err := json.Unmarshal(l.Detail, &d); err != nil {
		t.Fatal(err)
	}
	return d.Cost
}

// 价格接口：列表按号池里的模型；手动设价后补算之前的用量，之后的请求记录时就算好；删除恢复无价格。
func TestPricesEndpoints(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	postImport(t, srv, "/api/admin/accounts/import", `{"credential":"rt-1"}`)
	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"k"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)
	generateBody := func(body string) {
		resp := doReq(t, srv, http.MethodPost, "/v1/responses", map[string]string{"x-api-key": key.Secret}, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("generate: %d %s", resp.StatusCode, readBody(resp))
		}
		readBody(resp)
	}
	generate := func() { generateBody(responsesBody("hello world")) }
	type view struct {
		AutoSync bool `json:"auto_sync"`
		Models   []struct {
			Model  string   `json:"model"`
			IDs    []string `json:"ids"`
			Manual *struct {
				Source string `json:"source"`
			} `json:"manual"`
			Ref *struct {
				Model string `json:"model"`
				Price struct {
					Standard *struct {
						Input int64 `json:"input"`
					} `json:"standard"`
				} `json:"price"`
			} `json:"ref"`
		} `json:"models"`
		Targets []struct {
			Model string `json:"model"`
		} `json:"targets"`
	}
	getView := func(resp *http.Response) view {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("prices: %d %s", resp.StatusCode, readBody(resp))
		}
		var v view
		decode(t, resp, &v)
		return v
	}
	row := func(v view, model string) (ids []string, source string, ok bool) {
		for _, m := range v.Models {
			if m.Model == model {
				if m.Manual != nil {
					source = m.Manual.Source
				}
				return m.IDs, source, true
			}
		}
		return nil, "", false
	}

	v := getView(doReq(t, srv, http.MethodGet, "/api/admin/prices", nil, ""))
	if ids, source, ok := row(v, "mock-standard"); v.AutoSync || !ok || source != "" || len(ids) != 1 {
		t.Fatalf("initial view: %+v", v)
	}

	// 没有价格时请求不算费用。
	generate()
	if logs := waitUsage(t, st, 1); logs[0].CostNanos != nil {
		t.Fatalf("unpriced request got cost %d", *logs[0].CostNanos)
	}

	// 设价后补算：输入 × $1/M + 输出 × $2/M（每个 token 分别是 1000、2000 个十亿分之一美元）。
	want := func(l *store.UsageLog) int64 { return l.PromptTokens*1000 + l.OutputTokens*2000 }
	v = getView(doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-standard", nil, `{"standard":{"input":1,"output":2}}`))
	if _, source, _ := row(v, "mock-standard"); source != "manual" {
		t.Fatalf("after set: %+v", v)
	}
	logs := waitUsage(t, st, 1)
	if c := logs[0].CostNanos; c == nil || *c != want(logs[0]) || !usageDetailCost(t, logs[0]).Backfilled {
		t.Fatalf("backfilled cost: %v", c)
	}

	// 之后的请求记录时就算好。
	generate()
	logs = waitUsage(t, st, 2)
	if c := logs[0].CostNanos; c == nil || *c != want(logs[0]) {
		t.Fatalf("recorded cost: %v", c)
	}
	if cost := usageDetailCost(t, logs[0]); cost == nil || cost.Backfilled || cost.Model != "mock-standard" || cost.Input != 1_000_000 {
		t.Fatalf("recorded cost detail: %+v", cost)
	}

	// 价格按请求的服务档位：只设了标准档时 Fast 的请求不计价，设了 Fast 档后按它补算。
	generateBody(`{"model":"mock-standard","service_tier":"priority","input":"hi"}`)
	logs = waitUsage(t, st, 3)
	if logs[0].ServiceTier != "priority" || logs[0].CostNanos != nil {
		t.Fatalf("fast request without a fast price: %+v", logs[0].UsageRecord)
	}
	getView(doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-standard", nil,
		`{"standard":{"input":1,"output":2},"fast":{"input":2,"output":4}}`))
	logs = waitUsage(t, st, 3)
	if c := logs[0].CostNanos; c == nil || *c != 2*want(logs[0]) || usageDetailCost(t, logs[0]).Band != "fast" {
		t.Fatalf("fast cost: %v %+v", c, usageDetailCost(t, logs[0]))
	}

	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-standard", nil, `{"standard":{"input":-1,"output":2}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative price: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/bad%20name", nil, `{"standard":{"input":1,"output":2}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad model name: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-standard", nil, `{}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no band: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-standard", nil,
		`{"standard":{"input":1,"output":2,"long":{"threshold":0,"input":2,"output":4}}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("zero long context threshold: %d", resp.StatusCode)
	}
	// 按别的模型计价：行里带上那个模型生效的价格；可参照的模型不含按别的模型计价的；参照没有价格的模型时 400。
	v = getView(doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-review", nil, `{"ref":" mock-standard "}`))
	refModel, refInput := "", int64(0)
	for _, m := range v.Models {
		if m.Model == "mock-review" && m.Ref != nil && m.Ref.Price.Standard != nil {
			refModel, refInput = m.Ref.Model, m.Ref.Price.Standard.Input
		}
	}
	if refModel != "mock-standard" || refInput != 1_000_000 {
		t.Fatalf("ref row: %+v", v)
	}
	targets := map[string]bool{}
	for _, x := range v.Targets {
		targets[x.Model] = true
	}
	if !targets["mock-standard"] || targets["mock-review"] {
		t.Fatalf("targets: %+v", v.Targets)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-other", nil, `{"ref":"mock-unpriced"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ref to an unpriced model: %d", resp.StatusCode)
	}
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/prices/mock-other", nil, `{"ref":"mock-standard","standard":{"input":1,"output":2}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ref with bands: %d", resp.StatusCode)
	}

	v = getView(doReq(t, srv, http.MethodDelete, "/api/admin/prices/mock-standard", nil, ""))
	if _, source, _ := row(v, "mock-standard"); source != "" {
		t.Fatalf("after delete: %+v", v)
	}
	if resp := doReq(t, srv, http.MethodDelete, "/api/admin/prices/mock-standard", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete again: %d", resp.StatusCode)
	}
}
