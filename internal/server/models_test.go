package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// testToken 是测试导入的账号令牌（模拟上游认任何令牌，回复里带上它）。
const testToken = "tok_test"

// importAndKey 导入一个账号、建一个不限模型的 Key，返回带 Key 的请求头。
func importAndKey(t *testing.T, srv *httptest.Server) map[string]string {
	t.Helper()
	importTestAccount(t, srv, testToken)
	return map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"test"}`)}
}

// 模型：目录里的模型能查到（带日期后缀的去掉后找），没有的返回 404；Key 限制了模型时列表只列允许的，
// 不允许的模型请求返回 403。
func TestModelsOverHTTP(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	cases := []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/v1/models/mock-standard", "", http.StatusOK},
		{http.MethodGet, "/v1/models/mock-standard-20250929", "", http.StatusOK},
		{http.MethodGet, "/v1/models/mock-gone", "", http.StatusNotFound},
		{http.MethodPost, "/v1/responses", responsesBody("hi"), http.StatusOK},
		{http.MethodPost, "/v1/responses", `{"model":"mock-gone","input":"x"}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, tc.method, tc.path, auth, tc.body)
		out := readBody(resp)
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s：期望 %d，实际 %d %s", tc.method, tc.path, tc.want, resp.StatusCode, out)
		}
	}

	key := createTestKey(t, srv, `{"name":"max","allowed_models":["mock-max*"]}`)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/v1/models", map[string]string{"x-api-key": key}, ""), &list)
	if got := fmt.Sprint(list.Data); got != "[{mock-max}]" {
		t.Fatalf("只允许 mock-max 时 models = %s", got)
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/responses", map[string]string{"x-api-key": key}, responsesBody("hi")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("不允许的模型应返回 403，实际 %d", resp.StatusCode)
	}
	// 去掉日期后缀后匹配允许的模型。
	body := `{"model":"mock-max-20261001","input":"x"}`
	if resp := doReq(t, srv, http.MethodPost, "/v1/responses", map[string]string{"x-api-key": key}, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("规范化后允许的模型应能调用：%d %s", resp.StatusCode, readBody(resp))
	}
}
