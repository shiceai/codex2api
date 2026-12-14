package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
)

// 生图：请求体交给适配（模型换成别名解析后的），响应原样转发；用量记 openai_images 接口和图片输入，会话按 Codex 的
// turn metadata 认。
func TestImagesGeneration(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-aliases", nil, `{"use_presets":true,"rules":"dall-e-3 => mock-image"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("save aliases: %d %s", resp.StatusCode, readBody(resp))
	}
	h["X-Codex-Turn-Metadata"] = `{"session_id":"sess-1","turn_id":"turn-1"}`
	resp := doReq(t, srv, http.MethodPost, "/v1/images/generations", h, `{"prompt":"a cat","model":"dall-e-3","size":"auto"}`)
	body := readBody(resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") ||
		!strings.Contains(body, mockupstream.ImagePNG) {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if sent := up.LastBody(testToken); sent["model"] != "mock-image" || sent["prompt"] != "a cat" || sent["size"] != "auto" {
		t.Fatalf("sent body = %v", sent)
	}
	rec := waitUsage(t, st, 1)[0]
	var detail store.UsageDetail
	_ = json.Unmarshal(rec.Detail, &detail)
	if rec.Protocol != store.ProtocolOpenAIImages || rec.RequestModel != "dall-e-3" || rec.ResolvedModel != "mock-image" ||
		rec.ImageTokens != 40 || rec.PromptTokens != 50 || rec.OutputTokens != 1056 || detail.Affinity == nil ||
		detail.Affinity.Source != store.SessionCodexTurn {
		t.Fatalf("usage record = %+v, affinity = %+v", rec.UsageRecord, detail.Affinity)
	}
}

// 改图的 multipart 表单转成 JSON：image、image[] 按顺序进 images（data URL），mask 是对象，n 是数字，其余是字符串。
func TestImagesEditForm(t *testing.T) {
	up := mockupstream.NewServer()
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	png, _ := base64.StdEncoding.DecodeString(mockupstream.ImagePNG)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "make it <green>")
	for _, name := range []string{"image[]", "image[]", "mask"} {
		fw, _ := mw.CreateFormFile(name, "a.png")
		_, _ = fw.Write(png)
	}
	_ = mw.WriteField("model", "mock-image")
	_ = mw.WriteField("n", "2")
	_ = mw.Close()
	h["Content-Type"] = mw.FormDataContentType()
	resp := doReq(t, srv, http.MethodPost, "/v1/images/edits", h, buf.String())
	if body := readBody(resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	sent := up.LastBody(testToken)
	images, _ := sent["images"].([]any)
	mask, _ := sent["mask"].(map[string]any)
	url := "data:image/png;base64," + mockupstream.ImagePNG
	if sent["prompt"] != "make it <green>" || sent["model"] != "mock-image" || sent["n"] != float64(2) || len(images) != 2 ||
		images[1].(map[string]any)["image_url"] != url || mask["image_url"] != url {
		t.Fatalf("sent body = %v", sent)
	}
}

// 错误用 OpenAI 的格式：不支持流式、改图没有图片或图片格式不对、Key 不允许的模型、号池里没有能生图的账号。
func TestImagesErrors(t *testing.T) {
	up := mockupstream.NewServer()
	up.SetPlan("tok_free", mockupstream.Plan{Name: "Mock Free", Tier: "free"})
	svc, _ := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"chat","allowed_models":["mock-standard"]}`)}
	form := func(name string, data []byte) (string, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", "mock-image")
		if name != "" {
			fw, _ := mw.CreateFormFile(name, "a.txt")
			_, _ = fw.Write(data)
		}
		_ = mw.Close()
		return mw.FormDataContentType(), buf.String()
	}
	noImageType, noImage := form("", nil)
	textType, text := form("image", []byte("not an image"))

	cases := []struct {
		path, contentType, body string
		headers                 map[string]string
		status                  int
		msg                     string
	}{
		{"generations", "", `{"model":"mock-image","prompt":"x","stream":true}`, h, http.StatusBadRequest, "stream"},
		{"edits", noImageType, noImage, h, http.StatusBadRequest, "image"},
		{"edits", textType, text, h, http.StatusBadRequest, "unsupported image type"},
		{"generations", "", `{"model":"mock-image","prompt":"x"}`, limited, http.StatusForbidden, "not allowed"},
	}
	for _, tc := range cases {
		headers := map[string]string{}
		for k, v := range tc.headers {
			headers[k] = v
		}
		if tc.contentType != "" {
			headers["Content-Type"] = tc.contentType
		}
		resp := doReq(t, srv, http.MethodPost, "/v1/images/"+tc.path, headers, tc.body)
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if resp.StatusCode != tc.status || !strings.Contains(e.Error.Message, tc.msg) {
			t.Errorf("%s %q: status %d error %q, want %d %q", tc.path, tc.body, resp.StatusCode, e.Error.Message, tc.status, tc.msg)
		}
	}

	// 账号都是不能生图的套餐：403。
	svc2, _ := newTestServiceWith(t, up)
	srv2 := httptest.NewServer(svc2.Router())
	defer srv2.Close()
	importTestAccount(t, srv2, "tok_free")
	free := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv2, `{"name":"test"}`)}
	resp := doReq(t, srv2, http.MethodPost, "/v1/images/generations", free, `{"model":"mock-image","prompt":"x"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "can generate images") {
		t.Fatalf("free pool: status %d %s", resp.StatusCode, body)
	}
	if gen, _ := up.Calls("tok_free"); gen != 0 {
		t.Fatalf("不能生图的账号不应收到请求：%d", gen)
	}
}

// 没填模型时用上游默认的生图模型，请求体里由适配补上。
func TestImagesDefaultModel(t *testing.T) {
	up := mockupstream.NewServer()
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	resp := doReq(t, srv, http.MethodPost, "/v1/images/generations", h, `{"prompt":"a cat"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if sent := up.LastBody(testToken); sent["model"] != "mock-image" {
		t.Fatalf("sent body = %v", sent)
	}
	if rec := waitUsage(t, st, 1)[0]; rec.RequestModel != "mock-image" || rec.ResolvedModel != "mock-image" {
		t.Fatalf("usage record = %+v", rec.UsageRecord)
	}
}

// setImagePrice 写入 mock-image 的官方价（带图片单价）并重新加载价格表：它就成了官方的图片模型。
func setImagePrice(t *testing.T, svc *Service, st *store.Store) {
	t.Helper()
	price := `{"standard":{"input":5000000,"output":0,"cache_read":1250000},"image":{"input":8000000,"output":30000000,"cache_read":2000000}}`
	if err := st.UpsertModelPrices(context.Background(), []store.ModelPrice{{Model: "mock-image", Source: "official", Vendor: "openai",
		PriceJSON: price, UpdatedAt: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.prices.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// 官方的图片模型列进 OpenAI 格式的模型列表（号池里有能生图的账号时，受 Key 的允许模型和隐藏规则限制），Anthropic 格式
// 不列；对话接口用图片模型回 400，提示只能用生图接口。
func TestImagesModelList(t *testing.T) {
	up := mockupstream.NewServer()
	up.SetPlan("tok_free", mockupstream.Plan{Name: "Mock Free", Tier: "free"})
	svc, st := newTestServiceWith(t, up)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	setImagePrice(t, svc, st)
	listed := func(headers map[string]string) bool {
		t.Helper()
		resp := doReq(t, srv, http.MethodGet, "/v1/models", headers, "")
		body := readBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list models: %d %s", resp.StatusCode, body)
		}
		return strings.Contains(body, `"mock-image"`)
	}
	key := h["Authorization"][len("Bearer "):]
	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"chat","allowed_models":["mock-standard"]}`)}
	if !listed(h) || listed(map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}) || listed(limited) {
		t.Fatal("图片模型只列进 OpenAI 格式，Key 不允许时不列")
	}
	if resp := doReq(t, srv, http.MethodGet, "/v1/models/mock-image", h, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("get image model: %d %s", resp.StatusCode, readBody(resp))
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"mock-image","input":"hi"}`},
		{"/v1/chat/completions", `{"model":"mock-image","messages":[{"role":"user","content":"hi"}]}`},
	} {
		resp := doReq(t, srv, http.MethodPost, tc.path, h, tc.body)
		if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "only supported on /v1/images") {
			t.Errorf("%s: status %d %s", tc.path, resp.StatusCode, body)
		}
	}
	anth := map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}
	resp := doReq(t, srv, http.MethodPost, "/v1/messages", anth, `{"model":"mock-image","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if body := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"type":"error"`) ||
		!strings.Contains(body, "only supported on /v1/images") {
		t.Errorf("messages: status %d %s", resp.StatusCode, body)
	}
	if gen, _ := up.Calls(testToken); gen != 0 {
		t.Fatalf("图片模型的对话请求不应发给上游：%d", gen)
	}

	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-list", nil, `{"hidden":"mock-image"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("hide: %d %s", resp.StatusCode, readBody(resp))
	}
	if listed(h) {
		t.Fatal("隐藏的图片模型不应列出")
	}

	// 号池里只有不能生图的账号：不列。
	svc2, st2 := newTestServiceWith(t, up)
	srv2 := httptest.NewServer(svc2.Router())
	defer srv2.Close()
	importTestAccount(t, srv2, "tok_free")
	setImagePrice(t, svc2, st2)
	resp = doReq(t, srv2, http.MethodGet, "/v1/models", map[string]string{"Authorization": "Bearer " + createTestKey(t, srv2, `{"name":"test"}`)}, "")
	if body := readBody(resp); strings.Contains(body, "mock-image") {
		t.Fatalf("没有能生图的账号时不应列出：%s", body)
	}
}

// 图片模型按官方价列进价格表；生图的费用按文字、图片两种单价算。
func TestImagesPrice(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	h := importAndKey(t, srv)
	setImagePrice(t, svc, st)
	resp := doReq(t, srv, http.MethodGet, "/api/admin/prices", nil, "")
	var v struct {
		Models []struct {
			Model string   `json:"model"`
			IDs   []string `json:"ids"`
		} `json:"models"`
	}
	decode(t, resp, &v)
	found := false
	for _, m := range v.Models {
		if m.Model == "mock-image" && len(m.IDs) == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("价格表应列出图片模型：%+v", v.Models)
	}

	resp = doReq(t, srv, http.MethodPost, "/v1/images/generations", h, `{"model":"mock-image","prompt":"x"}`)
	if body := readBody(resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	// 文字 10 × $5/M + 图片 40 × $8/M + 输出 1056 × $30/M
	rec := waitUsage(t, st, 1)[0]
	if c := rec.CostNanos; c == nil || *c != 10*5000+40*8000+1056*30000 {
		t.Fatalf("cost = %v", c)
	}
}
