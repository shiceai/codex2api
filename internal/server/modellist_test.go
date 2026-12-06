package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 隐藏的模型：下游获取模型列表时不列（完整模型名和 * 通配都行，不分大小写），按名字查单个模型、调用照样能用；
// 规则里有空格时 400；设置重启后从库加载；管理端拿到不受规则影响的对外模型。
func TestHiddenModels(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	names := func() []string {
		t.Helper()
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/v1/models", auth, ""), &list)
		var out []string
		for _, m := range list.Data {
			out = append(out, m.ID)
		}
		return out
	}
	has := func(names []string, id string) bool {
		for _, n := range names {
			if n == id {
				return true
			}
		}
		return false
	}
	if got := names(); !has(got, "claude-opus-5-5") || !has(got, "claude-haiku-4-5") {
		t.Fatalf("默认应列出全部模型（Claude 用官方写法）：%v", got)
	}

	put := func(hidden string) *http.Response {
		raw, _ := json.Marshal(modelListView{Hidden: hidden})
		return doReq(t, srv, http.MethodPut, "/api/admin/settings/model-list", nil, string(raw))
	}
	if resp := put("# 不列 Opus\nClaude-Opus-5.5\n"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存规则：%d %s", resp.StatusCode, readBody(resp))
	}
	if got := names(); has(got, "claude-opus-5-5") || !has(got, "claude-haiku-4-5") {
		t.Fatalf("完整模型名（Kiro 的写法、不分大小写）只隐藏这一个：%v", got)
	}
	if resp := put("claude-haiku-4-5"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存规则：%d", resp.StatusCode)
	}
	if got := names(); has(got, "claude-haiku-4-5") || !has(got, "claude-opus-5-5") {
		t.Fatalf("官方写法的规则也能隐藏：%v", got)
	}
	if resp := doReq(t, srv, http.MethodGet, "/v1/models/claude-haiku-4-5", auth, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型按名字查应照样返回，实际 %d", resp.StatusCode)
	}
	body := strings.Replace(messagesBody("hi"), "claude-sonnet-4.5", "claude-haiku-4-5", 1)
	if resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("隐藏的模型应照样能调用，实际 %d %s", resp.StatusCode, readBody(resp))
	}

	if resp := put("claude-*"); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存通配规则：%d", resp.StatusCode)
	}
	if got := names(); len(got) != 0 {
		t.Fatalf("claude-* 应隐藏全部：%v", got)
	}
	var view struct {
		Settings modelListView     `json:"settings"`
		Models   []publicModelView `json:"models"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/model-list", nil, ""), &view)
	if view.Settings.Hidden != "claude-*" || len(view.Models) != 4 {
		t.Fatalf("管理端应拿到规则和不受规则影响的对外模型：%+v", view)
	}
	for _, m := range view.Models {
		if m.ID == "claude-opus-5-5" && m.UpstreamID != "claude-opus-5.5" {
			t.Fatalf("对外模型应带上 Kiro 的 ID：%+v", m)
		}
	}
	if resp := put("claude opus"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("规则里有空格应返回 400，实际 %d", resp.StatusCode)
	}

	// 新服务（相当于重启）从库加载规则。
	other, err := NewService(context.Background(), svc.cfg, st, svc.enc)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	if !other.hidden.hides("claude-haiku-4.5") || other.hidden.hides("grok-4.7") {
		t.Fatal("重启后应从库加载隐藏规则")
	}
}

// 列出自定义别名：默认关；打开后不带 * 的、能用的别名排在真实模型后面（保留大小写，显示名就是别名），
// 和真实模型的对外 ID 重名、被前面的规则抢先、带日期后缀不生效、目标不存在、通配的都不列；目标写官方写法或 Kiro 的 ID 都行；
// 号池本来就认的名字（带日期的官方写法）不走规则也能用，照样列出，目标是它实际对应的模型；Key 的"允许的模型"按目标判断；隐藏规则对别名同样生效；管理端拿到能列出的别名；设置重启后从库加载。
func TestListAliases(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	rules := strings.Join([]string{
		"My-Pro => claude-opus-5.5",
		"claude-haiku-4-5 => claude-opus-5.5",           // 和真实模型（官方写法）重名：用的是真实模型
		"ghost => claude-opus-9.9",                      // 目标不存在
		"fast-* => claude-haiku-4.5",                    // 通配
		"flash => claude-haiku-4-5",                     // 目标用官方写法
		"my-pro => claude-sonnet-5.5",                   // 被第一条抢先
		"old-20250101 => claude-opus-5.5",               // 日期后缀会被去掉，这条匹配不到
		"claude-haiku-4-5-20251001 => claude-haiku-4-5", // 号池本来就认（去掉日期就是 Haiku 4.5）
		"Claude-Haiku-4-5-20251001 => claude-haiku-4-5", // 同一个名字只差大小写：只列一次
	}, "\n")
	raw, _ := json.Marshal(modelAliasView{UsePresets: true, Rules: rules})
	if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-aliases", nil, string(raw)); resp.StatusCode != http.StatusOK {
		t.Fatalf("保存别名：%d %s", resp.StatusCode, readBody(resp))
	}
	putList := func(v modelListView) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if resp := doReq(t, srv, http.MethodPut, "/api/admin/settings/model-list", nil, string(raw)); resp.StatusCode != http.StatusOK {
			t.Fatalf("保存模型列表：%d %s", resp.StatusCode, readBody(resp))
		}
	}
	list := func(auth map[string]string) (ids []string, display map[string]string) {
		t.Helper()
		var out struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"data"`
		}
		decode(t, doReq(t, srv, http.MethodGet, "/v1/models", auth, ""), &out)
		display = map[string]string{}
		for _, m := range out.Data {
			ids = append(ids, m.ID)
			display[m.ID] = m.DisplayName
		}
		return ids, display
	}

	base, _ := list(auth)
	if strings.Contains(strings.Join(base, ","), "My-Pro") {
		t.Fatalf("默认不列别名：%v", base)
	}

	putList(modelListView{Hidden: "auto", ListAliases: true})
	got, display := list(auth)
	if want := strings.Join(append(append([]string{}, base...), "My-Pro", "flash", "claude-haiku-4-5-20251001"), ","); strings.Join(got, ",") != want {
		t.Fatalf("应只在真实模型后面列出能用的别名：%v，应为 %s", got, want)
	}
	if display["My-Pro"] != "My-Pro" {
		t.Fatalf("别名的显示名应是别名本身：%q", display["My-Pro"])
	}

	// Key 只允许 claude-haiku-4-5：目标是它的别名列出，目标是 Opus 的不列。
	limited := map[string]string{"x-api-key": createTestKey(t, srv, `{"name":"haiku-only","allowed_models":["claude-haiku-4-5"]}`)}
	if got, _ := list(limited); strings.Join(got, ",") != "claude-haiku-4-5,flash,claude-haiku-4-5-20251001" {
		t.Fatalf("Key 的允许模型应按别名的目标判断：%v", got)
	}

	putList(modelListView{Hidden: "auto\nFLASH", ListAliases: true})
	if got, _ := list(auth); strings.Join(got, ",") != strings.Join(append(append([]string{}, base...), "My-Pro", "claude-haiku-4-5-20251001"), ",") {
		t.Fatalf("隐藏规则应对别名生效：%v", got)
	}

	var view struct {
		Settings modelListView `json:"settings"`
		Aliases  []listedAlias `json:"aliases"`
	}
	decode(t, doReq(t, srv, http.MethodGet, "/api/admin/settings/model-list", nil, ""), &view)
	if !view.Settings.ListAliases || len(view.Aliases) != 3 || view.Aliases[0] != (listedAlias{ID: "My-Pro", Target: "claude-opus-5.5"}) ||
		view.Aliases[1] != (listedAlias{ID: "flash", Target: "claude-haiku-4-5"}) ||
		view.Aliases[2] != (listedAlias{ID: "claude-haiku-4-5-20251001", Target: "claude-haiku-4-5"}) {
		t.Fatalf("管理端应拿到开关和能列出的别名（不管隐藏规则）：%+v", view)
	}

	other, err := NewService(context.Background(), svc.cfg, st, svc.enc)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	if !other.listAliases.Load() {
		t.Fatal("重启后应从库加载列出别名的开关")
	}
}
