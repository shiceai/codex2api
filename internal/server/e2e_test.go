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
)

// newTestService 用模拟上游和临时数据库构造一个服务。
func newTestService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	return newTestServiceWith(t, mockupstream.Handler())
}

// newTestServiceWith 用给定的上游 handler 和临时数据库构造一个服务，opts 可以改配置。
func newTestServiceWith(t *testing.T, upstream http.Handler, opts ...func(*config.Config)) (*Service, *store.Store) {
	t.Helper()
	mock := httptest.NewServer(upstream)
	t.Cleanup(mock.Close)

	cfg := config.Config{
		DataDir:          t.TempDir(),
		AllowNoAdminAuth: true,
		RuntimeBase:      mock.URL,
		ManagementBase:   mock.URL,
		VersionURL:       mock.URL + "/metadata",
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
	svc, err := NewService(context.Background(), cfg, st, enc)
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })
	// 扣除 Kiro 系统提示默认开，会在后台发测量请求、多记用量，各测试按条数核对用量时不好算；默认关掉，测它的测试自己开。
	svc.relay.SetDeductSystemPrompt(false)
	return svc, st
}

// importTestAccount 经管理接口导入一个 Kiro API Key（模拟上游认任何 Key），返回账号 ID。
func importTestAccount(t *testing.T, srv *httptest.Server, key string) int64 {
	t.Helper()
	resp := doReq(t, srv, http.MethodPost, "/api/admin/accounts/import", nil, `{"api_key":"`+key+`"}`)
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

func TestEndToEndMessages(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	importTestAccount(t, srv, "ksk_e2e")
	secret := createTestKey(t, srv, `{"name":"test"}`)
	if !strings.HasPrefix(secret, "codex-") {
		t.Fatalf("unexpected key secret: %q", secret)
	}
	auth := map[string]string{"x-api-key": secret, "anthropic-version": "2023-06-01"}

	// 非流式：模型名按 Anthropic 写法给，回复里的 model 是客户端写的。
	body := `{"model":"claude-sonnet-4-5-20250929","max_tokens":100,"messages":[{"role":"user","content":"hello world"}]}`
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages: status %d body %s", resp.StatusCode, readBody(resp))
	}
	var msg map[string]any
	decode(t, resp, &msg)
	content, _ := msg["content"].([]any)
	if msg["type"] != "message" || msg["model"] != "claude-sonnet-4-5-20250929" || len(content) != 1 ||
		!strings.Contains(content[0].(map[string]any)["text"].(string), "Hello from ksk_e2e (claude-sonnet-4.5)") {
		t.Fatalf("unexpected message: %v", msg)
	}

	// 流式。
	resp = doReq(t, srv, http.MethodPost, "/v1/messages", map[string]string{"Authorization": "Bearer " + secret},
		strings.Replace(body, `"max_tokens":100`, `"max_tokens":100,"stream":true`, 1))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: status %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	stream := readBody(resp)
	for _, want := range []string{"event: message_start", "event: content_block_delta", "event: message_stop", "Hello "} {
		if !strings.Contains(stream, want) {
			t.Fatalf("stream should contain %q: %s", want, stream)
		}
	}

	// count_tokens：本地估算。
	resp = doReq(t, srv, http.MethodPost, "/v1/messages/count_tokens", auth, body)
	var counted struct {
		InputTokens int `json:"input_tokens"`
	}
	decode(t, resp, &counted)
	if counted.InputTokens <= 0 {
		t.Fatalf("count_tokens: %d", counted.InputTokens)
	}

	// 模型列表：Anthropic 格式，列出账号目录里的模型。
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

	// 用量记录：两次生成各一条，credit 记上。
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
		if r.StatusCode != http.StatusOK || r.Credits == nil || *r.Credits != 0.25 || r.ResolvedModel != "claude-sonnet-4.5" ||
			r.RequestModel != "claude-sonnet-4-5-20250929" || r.Protocol != store.ProtocolAnthropic {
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

// messagesBody 是一条只有一句用户消息的 Messages 请求体。
func messagesBody(text string) string {
	return `{"model":"claude-sonnet-4.5","max_tokens":100,"messages":[{"role":"user","content":"` + text + `"}]}`
}

// isGenerate 报告发往模拟上游的请求是不是生成请求（POST /）。
func isGenerate(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/"
}
