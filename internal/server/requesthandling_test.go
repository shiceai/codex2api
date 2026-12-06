package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/store"
)

// 远程图片内联：默认关，图片地址换成说明文字照常生成；打开后下载，地址不是公网时两种接口都按各自格式返回 400，
// 用量记成网关拒绝的 remote_image；设置重启后从库加载。
func TestRemoteImagesSetting(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)
	bearer := map[string]string{"Authorization": "Bearer " + auth["x-api-key"]}
	const imageURL = "http://127.0.0.1/a.png"
	messages := `{"model":"claude-sonnet-4-5","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"look"},` +
		`{"type":"image","source":{"type":"url","url":"` + imageURL + `"}}]}]}`
	chat := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + imageURL + `"}}]}]}`

	var view struct {
		Settings requestHandlingView `json:"settings"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/request-handling", nil, ""), &view)
	if view.Settings.RemoteImagesEnabled {
		t.Fatal("默认应关闭")
	}
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, messages); resp.StatusCode != http.StatusOK {
		t.Fatalf("关闭时应照常生成：%d %s", resp.StatusCode, readBody(resp))
	}

	resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/request-handling", nil, `{"remote_images_enabled":true}`)
	decode(t, resp, &view)
	if resp.StatusCode != http.StatusOK || !view.Settings.RemoteImagesEnabled {
		t.Fatalf("保存设置：%d %+v", resp.StatusCode, view)
	}

	check := func(name string, resp *http.Response, wantType string) {
		t.Helper()
		var e struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		decode(t, resp, &e)
		if resp.StatusCode != http.StatusBadRequest || e.Error.Type != "invalid_request_error" || e.Type != wantType ||
			!strings.Contains(e.Error.Message, "public IP") || strings.Contains(e.Error.Message, imageURL) {
			t.Fatalf("%s：%d %+v", name, resp.StatusCode, e)
		}
	}
	check("Messages", doReq(t, srv, http.MethodPost, "/v1/messages", auth, messages), "error")
	check("Chat Completions", doReq(t, srv, http.MethodPost, "/v1/chat/completions", bearer, chat), "")

	var rejected int
	for _, rec := range waitUsage(t, st, 3) {
		var d store.UsageDetail
		_ = json.Unmarshal(rec.Detail, &d)
		if rec.StatusCode == http.StatusBadRequest {
			if d.Error == nil || d.Error.Kind != "remote_image" || rec.AccountID != 0 {
				t.Fatalf("用量记录 = %+v %+v", rec, d.Error)
			}
			rejected++
		}
	}
	if rejected != 2 {
		t.Fatalf("应有 2 条网关拒绝的记录，实际 %d", rejected)
	}

	// 新服务（相当于重启）从库加载。
	other, err := NewService(context.Background(), svc.cfg, st, svc.enc)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	srv2 := httptest.NewServer(other.Router())
	defer srv2.Close()
	check("重启后", doReq(t, srv2, http.MethodPost, "/v1/messages", auth, messages), "error")
}
