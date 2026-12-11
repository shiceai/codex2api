package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 官方 Codex CLI 的模型目录（/v1/models?client_version=）：没有目录时 503；client_version 不合法时 400；有目录时
// 返回 {"models":[…]}，每项是上游的原样对象，不让缓存；隐藏规则和 Key 的允许的模型同普通列表；打开"列出自定义别名"
// 时别名排在后面，对象用目标的，只换 slug；关着时不列；Anthropic 的请求头照旧走 Anthropic 列表。
func TestCodexCatalog(t *testing.T) {
	svc, _ := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	key := createTestKey(t, srv, `{"name":"test"}`)
	auth := map[string]string{"Authorization": "Bearer " + key}
	const path = "/v1/models?client_version=0.175.0"

	resp := doReq(t, srv, http.MethodGet, path, auth, "")
	if out := readBody(resp); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(out, "model_catalog_unavailable") {
		t.Fatalf("没有目录时应返回 503：%d %s", resp.StatusCode, out)
	}
	importTestAccount(t, srv, testToken)

	type entry struct {
		Slug       string `json:"slug"`
		ID         string `json:"id"`
		Visibility string `json:"visibility"`
	}
	catalog := func(headers map[string]string) []entry {
		t.Helper()
		resp := doReq(t, srv, http.MethodGet, path, headers, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("取目录：%d %s", resp.StatusCode, readBody(resp))
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "private, no-store" {
			t.Fatalf("Cache-Control = %q", cc)
		}
		if resp.Header.Get("ETag") != "" {
			t.Fatal("目录不应带 ETag")
		}
		var out struct {
			Models []entry `json:"models"`
		}
		decode(t, resp, &out)
		return out.Models
	}
	slugs := func(list []entry) string {
		var s []string
		for _, e := range list {
			s = append(s, e.Slug)
		}
		return strings.Join(s, ",")
	}

	got := catalog(auth)
	if slugs(got) != "mock-mini,mock-standard,mock-max" || got[0].ID != "mock-mini" || got[0].Visibility != "list" {
		t.Fatalf("目录应按上游的顺序给原样对象：%+v", got)
	}

	// 按 Accept-Encoding 压缩，解开后内容一样。
	plain := ""
	for _, enc := range []string{"identity", "zstd,gzip", "gzip"} {
		resp := doReq(t, srv, http.MethodGet, path, map[string]string{"Authorization": "Bearer " + key, "Accept-Encoding": enc}, "")
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := map[string]string{"identity": "", "zstd,gzip": "zstd", "gzip": "gzip"}[enc]
		if ce := resp.Header.Get("Content-Encoding"); ce != want || resp.Header.Get("Vary") != "Accept-Encoding" {
			t.Fatalf("Accept-Encoding %q：Content-Encoding = %q，Vary = %q", enc, ce, resp.Header.Get("Vary"))
		}
		body, err := decodeBody(resp.Header.Values("Content-Encoding"), raw, 1<<24)
		if err != nil {
			t.Fatalf("%s 解不开：%v", enc, err)
		}
		if plain == "" {
			plain = string(body)
		} else if string(body) != plain {
			t.Fatalf("%s 解开后内容不一样", enc)
		}
	}

	for _, v := range []string{"0.175.0 ", "1/2", strings.Repeat("1", 65)} {
		resp := doReq(t, srv, http.MethodGet, "/v1/models?client_version="+strings.ReplaceAll(v, " ", "%20"), auth, "")
		if out := readBody(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out, "invalid_client_version") {
			t.Fatalf("client_version %q 应返回 400：%d %s", v, resp.StatusCode, out)
		}
	}
	if resp := doReq(t, srv, http.MethodGet, "/v1/models?client_version=+", auth, ""); resp.StatusCode != http.StatusOK ||
		!strings.Contains(readBody(resp), `"data"`) {
		t.Fatal("client_version 是空白时应按普通模型列表返回")
	}
	anth := map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}
	if out := readBody(doReq(t, srv, http.MethodGet, path, anth, "")); !strings.Contains(out, `"data"`) {
		t.Fatalf("Anthropic 请求头应返回 Anthropic 列表：%s", out)
	}

	limited := map[string]string{"Authorization": "Bearer " + createTestKey(t, srv, `{"name":"max","allowed_models":["mock-max*"]}`)}
	if s := slugs(catalog(limited)); s != "mock-max" {
		t.Fatalf("只允许 mock-max 时目录 = %s", s)
	}

	put := func(path string, v any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if resp := doReq(t, srv, http.MethodPut, path, nil, string(raw)); resp.StatusCode != http.StatusOK {
			t.Fatalf("保存 %s：%d %s", path, resp.StatusCode, readBody(resp))
		}
	}
	put("/api/admin/settings/model-aliases", modelAliasView{UsePresets: true, Rules: "My-Pro => mock-max\nhidden-alias => mock-mini"})
	if s := slugs(catalog(auth)); s != "mock-mini,mock-standard,mock-max" {
		t.Fatalf("没打开列出自定义别名时不列别名：%s", s)
	}
	put("/api/admin/settings/model-list", modelListView{Hidden: "mock-standard\nhidden-alias", ListAliases: true})
	got = catalog(auth)
	if slugs(got) != "mock-mini,mock-max,My-Pro" || got[2].ID != "mock-max" {
		t.Fatalf("隐藏的模型和别名不列，别名用目标的对象、只换 slug：%+v", got)
	}
	if s := slugs(catalog(limited)); s != "mock-max,My-Pro" {
		t.Fatalf("Key 的允许的模型按别名的目标判断：%s", s)
	}
}
