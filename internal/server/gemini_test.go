package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/store"
)

func geminiHeaders(t *testing.T, srv *httptest.Server) (map[string]string, string) {
	t.Helper()
	key := importAndKey(t, srv)["x-api-key"]
	return map[string]string{"x-goog-api-key": key}, key
}

// 非流式：x-goog-api-key 鉴权，回 GenerateContentResponse；用量记 gemini 接口和客户端的模型名。
func TestGeminiGenerate(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h, _ := geminiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1beta/models/claude-sonnet-4-5:generateContent", h,
		`{"systemInstruction":{"parts":[{"text":"be brief"}]},"contents":[{"role":"user","parts":[{"text":"hello there"}]}]}`)
	raw := readBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	r := gjson.Parse(raw)
	if r.Get("candidates.0.content.parts.0.text").String() != "Hello from ksk_test (claude-sonnet-4.5)." ||
		r.Get("candidates.0.finishReason").String() != "STOP" || r.Get("modelVersion").String() != "claude-sonnet-4-5" ||
		r.Get("usageMetadata.promptTokenCount").Int() <= 0 || r.Get("usageMetadata.candidatesTokenCount").Int() <= 0 {
		t.Fatalf("response = %s", raw)
	}
	rec := waitUsage(t, st, 1)[0]
	if rec.Protocol != store.ProtocolGemini || rec.RequestModel != "claude-sonnet-4-5" || rec.ResolvedModel != "claude-sonnet-4.5" || rec.Stream {
		t.Fatalf("usage record = %+v", rec)
	}
}

// 流式：/v1 前缀和 ?key= 也行；要了思考摘要时先出 thought part，签名挂在正文第一块上，最后一块带 finishReason 和用量。
func TestGeminiStream(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	_, key := geminiHeaders(t, srv)

	resp := doReq(t, srv, http.MethodPost, "/v1/models/claude-opus-5-5:streamGenerateContent?alt=sse&key="+key, nil,
		`{"contents":[{"parts":[{"text":"stream me"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high","includeThoughts":true}}}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), readBody(resp))
	}
	var thought, text, sig, finish string
	var usage int64
	for _, block := range strings.Split(strings.TrimSpace(readBody(resp)), "\n\n") {
		c := gjson.Parse(strings.TrimPrefix(block, "data: "))
		for _, p := range c.Get("candidates.0.content.parts").Array() {
			if p.Get("thought").Bool() {
				thought += p.Get("text").String()
			} else {
				text += p.Get("text").String()
			}
			if s := p.Get("thoughtSignature").String(); s != "" {
				sig = s
			}
		}
		if f := c.Get("candidates.0.finishReason").String(); f != "" {
			finish, usage = f, c.Get("usageMetadata.promptTokenCount").Int()
		}
	}
	if thought != "Let me think." || text != "Hello from ksk_test (claude-opus-5.5)." || sig != "mock-signature" || finish != "STOP" || usage <= 0 {
		t.Fatalf("thought %q text %q sig %q finish %q usage %d", thought, text, sig, finish, usage)
	}
}

// 模型列表：/v1beta/models 和带 Gemini Key 写法的 /v1/models 是 Gemini 格式；单个模型认 models/ 前缀；countTokens 本地估算。
func TestGeminiModelsAndCount(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h, key := geminiHeaders(t, srv)

	for _, path := range []string{"/v1beta/models", "/v1/models?key=" + key} {
		hdr := h
		if strings.Contains(path, "key=") {
			hdr = nil
		}
		raw := readBody(doReq(t, srv, http.MethodGet, path, hdr, ""))
		models := gjson.Get(raw, "models").Array()
		if len(models) == 0 || !strings.HasPrefix(models[0].Get("name").String(), "models/") ||
			models[0].Get("supportedGenerationMethods.0").String() != "generateContent" {
			t.Fatalf("%s: %s", path, raw)
		}
	}
	raw := readBody(doReq(t, srv, http.MethodGet, "/v1beta/models/models%2Fclaude-sonnet-4-5", h, ""))
	if gjson.Get(raw, "name").String() != "models/claude-sonnet-4-5" {
		t.Fatalf("model = %s", raw)
	}
	resp := doReq(t, srv, http.MethodPost, "/v1beta/models/claude-sonnet-4-5:countTokens", h, `{"contents":[{"parts":[{"text":"hello there"}]}]}`)
	var count struct {
		TotalTokens int `json:"totalTokens"`
	}
	decode(t, resp, &count)
	if resp.StatusCode != http.StatusOK || count.TotalTokens <= 0 {
		t.Fatalf("countTokens: %d %+v", resp.StatusCode, count)
	}
}

// 错误用 Gemini 的格式（code、message、status）。
func TestGeminiErrors(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h, _ := geminiHeaders(t, srv)

	cases := []struct {
		headers      map[string]string
		path, body   string
		code         int
		status, want string
	}{
		{nil, "/v1beta/models/claude-sonnet-4-5:generateContent", `{"contents":[{"parts":[{"text":"x"}]}]}`, 401, "UNAUTHENTICATED", "missing API key"},
		{h, "/v1beta/models/claude-opus-9:generateContent", `{"contents":[{"parts":[{"text":"x"}]}]}`, 404, "NOT_FOUND", "claude-opus-9"},
		{h, "/v1beta/models/claude-sonnet-4-5:embedContent", `{}`, 400, "INVALID_ARGUMENT", "unsupported method"},
		{h, "/v1beta/models/claude-sonnet-4-5:generateContent", `{"contents":[{"parts":[{"text":"x"}]}],"cachedContent":"cachedContents/1"}`, 400, "INVALID_ARGUMENT", "cachedContent"},
		{h, "/v1beta/files", `{}`, 404, "NOT_FOUND", "unknown path"}, // 没有的接口不回退到前端页面
	}
	for _, tc := range cases {
		resp := doReq(t, srv, http.MethodPost, tc.path, tc.headers, tc.body)
		var e struct {
			Error struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Status  string `json:"status"`
			} `json:"error"`
		}
		raw := readBody(resp)
		_ = json.Unmarshal([]byte(raw), &e)
		if resp.StatusCode != tc.code || e.Error.Code != tc.code || e.Error.Status != tc.status || !strings.Contains(e.Error.Message, tc.want) {
			t.Errorf("%s: %d %s", tc.path, resp.StatusCode, raw)
		}
	}
}
