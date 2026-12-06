package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 读设置：库里没有时用默认值，缺的字段取默认值；不是合法 JSON 或校验不过时整体用默认值。
func TestJSONSettingLoad(t *testing.T) {
	type demo struct {
		A int    `json:"a"`
		B string `json:"b"`
	}
	c := jsonSetting[demo]{
		key:      "demo",
		name:     "测试设置",
		defaults: func() demo { return demo{A: 1, B: "x"} },
		validate: func(v demo) error {
			if v.A < 0 {
				return errors.New("a must be >= 0")
			}
			return nil
		},
	}
	_, st := newTestService(t)
	ctx := context.Background()
	cases := []struct {
		name   string
		stored string // 空表示库里没有
		want   demo
	}{
		{"库里没有", "", demo{1, "x"}},
		{"缺的字段取默认值", `{"a":5}`, demo{5, "x"}},
		{"完整", `{"a":2,"b":"y"}`, demo{2, "y"}},
		{"不是合法 JSON", `{"a":`, demo{1, "x"}},
		{"校验不过", `{"a":-1,"b":"y"}`, demo{1, "x"}},
	}
	for _, tc := range cases {
		if tc.stored != "" {
			if err := st.SetSetting(ctx, c.key, tc.stored); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.load(ctx, st)
		if err != nil || got != tc.want {
			t.Errorf("%s：期望 %+v，实际 %+v %v", tc.name, tc.want, got, err)
		}
	}
}

// 模型列表设置：默认值、规则不合法 400、保存后读回并立即生效、库里的值不合法时读到默认值。
func TestJSONSettingEndpoints(t *testing.T) {
	svc, st := newTestService(t)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	ctx := context.Background()

	var got struct {
		Settings modelListView `json:"settings"`
	}
	const ml = "/api/admin/settings/model-list"
	decode(t, doReq(t, srv, http.MethodGet, ml, nil, ""), &got)
	if got.Settings != modelListSetting.defaults() || got.Settings.Hidden != "auto" || !svc.hidden.hides("auto") {
		t.Fatalf("默认应隐藏 auto：%+v", got.Settings)
	}
	if r := doReq(t, srv, http.MethodPut, ml, nil, `{"hidden":"two words"}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("不合法的规则应返回 400，实际 %d", r.StatusCode)
	}
	decode(t, doReq(t, srv, http.MethodPut, ml, nil, `{"hidden":"claude-haiku-*"}`), &got)
	if got.Settings.Hidden != "claude-haiku-*" || !svc.hidden.hides("claude-haiku-4.5") {
		t.Fatalf("保存后应读回并生效：%+v", got.Settings)
	}

	// 库里的值不合法：读到的是默认值，和启动时实际生效的一致。
	if err := st.SetSetting(ctx, modelListSetting.key, `{"hidden":"a b"}`); err != nil {
		t.Fatal(err)
	}
	decode(t, doReq(t, srv, http.MethodGet, ml, nil, ""), &got)
	if got.Settings != modelListSetting.defaults() {
		t.Fatalf("库里的值不合法时应读到默认值，实际 %+v", got.Settings)
	}
}
