package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
)

// 生成失败时客户端只拿到通用提示和请求 ID，拿不到上游地址等内部细节。
func TestGenerateFailureHidesInternalError(t *testing.T) {
	mock := mockupstream.NewServer()
	// 生成接口一律断开连接，其它接口（导入账号用的控制面）照常。
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isGenerate(r) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		mock.ServeHTTP(w, r)
	})
	svc, _ := newTestServiceWith(t, upstream)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"credential":"tok_mock"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import account: status %d body %s", resp.StatusCode, readBody(resp))
	}
	resp = doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, `{"name":"err-test"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)

	resp = doReq(t, srv, http.MethodPost, "/v1/responses", map[string]string{"Authorization": "Bearer " + key.Secret}, responsesBody("hi"))
	reqID := resp.Header.Get("X-Request-Id")
	body := readBody(resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("上游连不上应返回 503，实际 %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "request id: "+reqID) {
		t.Fatalf("错误信息应带请求 ID %s：%s", reqID, body)
	}
	for _, leak := range []string{"127.0.0.1", "amazonaws", "EOF", "Post "} {
		if strings.Contains(body, leak) {
			t.Fatalf("错误信息泄露了内部细节 %q：%s", leak, body)
		}
	}
}

// 请求体超限不静默截断：OpenAI 格式回 400 加错误代码 request_too_large，Anthropic 格式照官方回 413（管理端也是 413），
// 生成请求另记一条用量；管理端非法 JSON 返回 400，空请求体按 {} 处理。
func TestRequestBodyLimits(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, "")
	var key struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &key)
	if key.Secret == "" {
		t.Fatal("空请求体应能创建 Key")
	}
	auth := map[string]string{"Authorization": "Bearer " + key.Secret}

	huge := responsesBody(strings.Repeat("a", inboundBodyLimit))
	anthropicAuth := map[string]string{"x-api-key": key.Secret, "anthropic-version": "2023-06-01"}
	cases := []struct {
		name    string
		path    string
		headers map[string]string
		body    string
		want    int
		inBody  string // 响应体里应有的片段，空时不查
	}{
		{"生成请求超过上限", "/v1/responses", auth, huge, http.StatusBadRequest,
			`"code":"request_too_large","message":"request body exceeds 64 MiB"`},
		{"Anthropic 计数超过上限", "/v1/messages/count_tokens", anthropicAuth, huge, http.StatusRequestEntityTooLarge,
			`"type":"request_too_large"`},
		{"导入账号超过 68 KiB", "/api/admin/accounts/import", nil, `{"credential":"` + strings.Repeat("a", 1<<17) + `"}`, http.StatusRequestEntityTooLarge, ""},
		{"创建 Key 非法 JSON", "/api/admin/keys", nil, `{"name":`, http.StatusBadRequest, ""},
		{"导入账号非法 JSON", "/api/admin/accounts/import", nil, `not json`, http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		resp := doReq(t, srv, http.MethodPost, tc.path, tc.headers, tc.body)
		body := readBody(resp)
		if resp.StatusCode != tc.want || !strings.Contains(body, tc.inBody) {
			t.Errorf("%s：期望 %d 带 %s，实际 %d %.200s", tc.name, tc.want, tc.inBody, resp.StatusCode, body)
		}
	}

	// 用量异步落库：只有生成请求那条，模型从请求体开头取到，说明里带上大小。
	for i := 0; ; i++ {
		recs, _ := st.RecentUsage(context.Background(), 10)
		if len(recs) > 0 || i == 100 {
			if len(recs) != 1 {
				t.Fatalf("应只记生成请求的一条用量：%d 条", len(recs))
			}
			r := recs[0]
			if r.StatusCode != http.StatusBadRequest || r.RequestModel != "mock-standard" || r.APIKeyID == 0 ||
				!strings.Contains(string(r.Detail), `"kind":"request_too_large"`) || !strings.Contains(string(r.Detail), "exceeds 64 MiB (64.0 MiB)") {
				t.Fatalf("请求体太大的用量记录不对：%+v %s", r, r.Detail)
			}
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// 概览接口查库出错时返回 500，不把错误吞掉显示成 0。
func TestOverviewReportsStoreError(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()

	if resp := doReq(t, srv, http.MethodGet, "/api/admin/overview", nil, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("正常时应返回 200，实际 %d", resp.StatusCode)
	}
	st.Close()
	resp := doReq(t, srv, http.MethodGet, "/api/admin/overview", nil, "")
	body := readBody(resp)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("查库出错时应返回 500，实际 %d %s", resp.StatusCode, body)
	}
}

// 前端用 History 模式，未匹配的路径回退到 index.html；接口路径不回退，返回 JSON 404。
func TestUnknownAPIPathsReturnJSON(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	for _, path := range []string{"/v1/nope", "/v1/messages/nope", "/api/nope"} {
		resp := doReq(t, srv, http.MethodGet, path, nil, "")
		body := readBody(resp)
		if resp.StatusCode != http.StatusNotFound || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("%s: %d %s %s", path, resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
	}
}
