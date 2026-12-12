package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/config"
	"github.com/shiceai/codex2api/internal/cryptox"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// newTestService 用模拟上游和临时数据库构造一个服务。
func newTestService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	return newTestServiceWith(t, mockupstream.NewServer())
}

// newTestServiceWith 用临时数据库构造一个服务，上游是接到 upstream（通常是模拟上游，或包着它改写部分请求的
// handler）的模拟适配；opts 可以改配置。
func newTestServiceWith(t *testing.T, handler http.Handler, opts ...func(*config.Config)) (*Service, *store.Store) {
	t.Helper()
	mock := httptest.NewServer(handler)
	t.Cleanup(mock.Close)
	return newTestServiceUp(t, &mockupstream.Adapter{Base: mock.URL}, opts...)
}

// newTestServiceUp 同 newTestServiceWith，但直接给上游适配（如包着模拟适配、另外实现某个接口的测试类型）。
func newTestServiceUp(t *testing.T, up upstream.Upstream, opts ...func(*config.Config)) (*Service, *store.Store) {
	t.Helper()
	cfg := config.Config{
		DataDir:          t.TempDir(),
		AllowNoAdminAuth: true,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	enc, err := cryptox.New([]byte("test-key-material"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	svc, err := NewService(context.Background(), cfg, st, enc, up)
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })
	return svc, st
}

// importTestAccount 经管理接口导入一个账号（模拟上游的凭据是任意不含空白的令牌），返回账号 ID。
func importTestAccount(t *testing.T, srv *httptest.Server, token string) int64 {
	t.Helper()
	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"credential":"`+token+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import account: status %d body %s", resp.StatusCode, readBody(resp))
	}
	var out struct {
		Account struct {
			ID int64 `json:"id"`
		} `json:"account"`
	}
	decode(t, resp, &out)
	return out.Account.ID
}

// createTestKey 经管理接口建一个下游 API Key，返回明文。
func createTestKey(t *testing.T, srv *httptest.Server, body string) string {
	t.Helper()
	resp := doReq(t, srv, http.MethodPost, "/api/admin/keys", nil, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create key: status %d body %s", resp.StatusCode, readBody(resp))
	}
	var keyResp struct {
		Secret string `json:"secret"`
	}
	decode(t, resp, &keyResp)
	return keyResp.Secret
}

func TestEndToEndResponses(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	importTestAccount(t, srv, "tok_e2e")
	secret := createTestKey(t, srv, `{"name":"test"}`)
	if !strings.HasPrefix(secret, "codex-") {
		t.Fatalf("unexpected key secret: %q", secret)
	}
	auth := map[string]string{"Authorization": "Bearer " + secret}

	// 非流式：回最终的响应对象。
	body := responsesBody("hello world")
	resp := doReq(t, srv, http.MethodPost, "/v1/responses", auth, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("responses: status %d body %s", resp.StatusCode, readBody(resp))
	}
	var out struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	decode(t, resp, &out)
	if out.Object != "response" || out.Status != "completed" || len(out.Output) != 1 ||
		!strings.Contains(out.Output[0].Content[0].Text, "Hello from tok_e2e (mock-standard)") {
		t.Fatalf("unexpected response: %+v", out)
	}

	// 流式：原样转发事件。
	resp = doReq(t, srv, http.MethodPost, "/v1/responses", auth, strings.Replace(body, `"input"`, `"stream":true,"input"`, 1))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: status %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	stream := readBody(resp)
	for _, want := range []string{"event: response.created", "event: response.output_text.delta", "event: response.completed", "Hello "} {
		if !strings.Contains(stream, want) {
			t.Fatalf("stream should contain %q: %s", want, stream)
		}
	}

	// 模型列表：OpenAI 格式，列出账号目录里的模型。
	resp = doReq(t, srv, http.MethodGet, "/v1/models", auth, "")
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	decode(t, resp, &list)
	if len(list.Data) != len(mockupstream.DefaultModels) {
		t.Fatalf("models: %+v", list)
	}

	// 用量记录：两次生成各一条，记上游报的 token。
	if err := svc.relay.Close(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var records []*store.UsageRecord
	for time.Now().Before(deadline) {
		records, _ = st.RecentUsage(ctx, 10)
		if len(records) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 usage records, got %d", len(records))
	}
	for _, r := range records {
		if r.StatusCode != http.StatusOK || r.TotalTokens != 37 || r.ResolvedModel != "mock-standard" ||
			r.RequestModel != "mock-standard" || r.Protocol != store.ProtocolOpenAIResponses {
			t.Fatalf("usage record: %+v", r)
		}
	}
}

// 没带 Key 返回 401，错误格式按入站接口：带 anthropic-version 头的是 Messages 格式，不带的是 OpenAI 格式。
func TestMissingAPIKeyRejected(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	resp := doReq(t, srv, http.MethodGet, "/v1/models", map[string]string{"anthropic-version": "2023-06-01"}, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", resp.StatusCode)
	}
	var body map[string]any
	decode(t, resp, &body)
	if body["type"] != "error" {
		t.Fatalf("error should be in Messages format: %v", body)
	}
	resp = doReq(t, srv, http.MethodGet, "/v1/models", nil, "")
	body = nil
	decode(t, resp, &body)
	if e, _ := body["error"].(map[string]any); resp.StatusCode != http.StatusUnauthorized || e["type"] != "authentication_error" {
		t.Fatalf("error should be in OpenAI format: %d %v", resp.StatusCode, body)
	}
}

// --- helpers ---

func doReq(t *testing.T, srv *httptest.Server, method, path string, headers map[string]string, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, path, err)
	}
	return resp
}

func readBody(resp *http.Response) string {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

func decode(t *testing.T, resp *http.Response, out any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

// responsesBody 是一条只有一句用户消息的 Responses 请求体（模型 mock-standard）。
func responsesBody(text string) string {
	return `{"model":"mock-standard","input":[{"role":"user","content":[{"type":"input_text","text":"` + text + `"}]}]}`
}

// isGenerate 报告发往模拟上游的请求是不是生成请求（POST /v1/responses）。
func isGenerate(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/v1/responses"
}
