package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// testKiroKey 是测试导入的 Kiro API Key（模拟上游认任何 Key，回复里带上它）。
const testKiroKey = "ksk_test"

// importAndKey 导入一个账号、建一个不限模型的 Key，返回带 Key 的请求头。
func importAndKey(t *testing.T, srv *httptest.Server) map[string]string {
	t.Helper()
	importTestAccount(t, srv, testKiroKey)
	return map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"test"}`)}
}

// 模型：目录里的模型能查到（Anthropic 写法按规范化后的 ID 找），没有的返回 404；Key 限制了模型时列表只列允许的，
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
		{http.MethodGet, "/v1/models/claude-sonnet-4-5-20250929", "", http.StatusOK},
		{http.MethodGet, "/v1/models/claude-opus-9", "", http.StatusNotFound},
		{http.MethodPost, "/v1/messages", messagesBody("hi"), http.StatusOK},
		{http.MethodPost, "/v1/messages", `{"model":"claude-opus-9","max_tokens":10,"messages":[{"role":"user","content":"x"}]}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, tc.method, tc.path, auth, tc.body)
		out := readBody(resp)
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s：期望 %d，实际 %d %s", tc.method, tc.path, tc.want, resp.StatusCode, out)
		}
	}

	key := createTestKey(t, srv, `{"name":"opus","allowed_models":["claude-opus-*"]}`)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/v1/models", map[string]string{"x-api-key": key}, ""), &list)
	if got := fmt.Sprint(list.Data); got != "[{claude-opus-5-5}]" {
		t.Fatalf("只允许 Opus 时 models = %s", got)
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", map[string]string{"x-api-key": key}, messagesBody("hi")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("不允许的模型应返回 403，实际 %d", resp.StatusCode)
	}
	// Anthropic 写法规范化后匹配允许的模型。
	body := `{"model":"claude-opus-5-5-20261001","max_tokens":10,"messages":[{"role":"user","content":"x"}]}`
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", map[string]string{"x-api-key": key}, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("规范化后允许的模型应能调用：%d %s", resp.StatusCode, readBody(resp))
	}
}
