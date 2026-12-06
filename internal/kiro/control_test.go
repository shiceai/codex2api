package kiro

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 额度：先用旧版本号查，上游说版本太旧时换当前版本号；credit 汇总订阅、有效的试用和奖励额度；
// 请求头带 tokentype 和 IDE 风格的 UA。
func TestUsageLimits(t *testing.T) {
	var mu sync.Mutex
	var uas []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas = append(uas, r.Header.Get("User-Agent"))
		mu.Unlock()
		if r.URL.Path != "/getUsageLimits" || r.URL.Query().Get("resourceType") != "AGENTIC_REQUEST" || r.Header.Get("Tokentype") != "API_KEY" ||
			r.Header.Get("Authorization") != "Bearer ksk_abc" || !r.Close {
			http.Error(w, "bad request shape", http.StatusTeapot)
			return
		}
		if strings.Contains(r.Header.Get("User-Agent"), "KiroIDE-0.9.2-") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"This version of Kiro is no longer supported","reason":"FEATURE_NOT_SUPPORTED"}`))
			return
		}
		future := float64(time.Now().Add(48 * time.Hour).Unix())
		past := float64(time.Now().Add(-time.Hour).Unix())
		_, _ = w.Write([]byte(`{
			"nextDateReset": 1798761600,
			"subscriptionInfo": {"subscriptionTitle": "KIRO PRO", "overageCapability": "OVERAGE_CAPABLE"},
			"userInfo": {"email": "a@example.com"},
			"usageBreakdownList": [
				{"resourceType": "VIBE", "currentUsage": 1, "usageLimit": 2},
				{"resourceType": "CREDIT", "currentUsageWithPrecision": 12.5, "usageLimitWithPrecision": 1000,
				 "freeTrialInfo": {"freeTrialStatus": "ACTIVE", "currentUsageWithPrecision": 3, "usageLimitWithPrecision": 500, "freeTrialExpiry": ` + ftoa(future) + `},
				 "bonuses": [
					{"status": "ACTIVE", "currentUsage": 1, "usageLimit": 100, "expiresOn": ` + ftoa(future) + `},
					{"status": "ACTIVE", "currentUsage": 9, "usageLimit": 9, "expiresOn": ` + ftoa(past) + `},
					{"status": "EXPIRED", "currentUsage": 0, "usageLimit": 50}
				 ]}
			]}`))
	}))
	defer srv.Close()
	c := NewClient(Options{ManagementBase: srv.URL, Version: "2.4.0"})
	u, err := c.UsageLimits(context.Background(), "", Credential{APIKey: "ksk_abc"})
	if err != nil {
		t.Fatal(err)
	}
	if len(uas) != 2 || !strings.Contains(uas[0], "KiroIDE-0.9.2-"+MachineID("ksk_abc")) || !strings.Contains(uas[1], "KiroIDE-2.4.0-") {
		t.Fatalf("版本号回退：%v", uas)
	}
	if u.Subscription() != "KIRO PRO" || u.Email() != "a@example.com" {
		t.Fatalf("订阅和邮箱：%q %q", u.Subscription(), u.Email())
	}
	cr, ok := u.Credits(time.Now())
	if !ok || cr.Used != 16.5 || cr.Limit != 1600 || cr.ResetAt.Unix() != 1798761600 {
		t.Fatalf("credit：%+v %v", cr, ok)
	}
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// 缺字段时不当成用了 0。
func TestCreditsMissing(t *testing.T) {
	u := &UsageLimits{UsageBreakdownList: []UsageBreakdown{{ResourceType: "CREDIT"}}}
	if _, ok := u.Credits(time.Now()); ok {
		t.Fatal("缺用量字段时 ok 应为 false")
	}
	if _, ok := (&UsageLimits{}).Credits(time.Now()); ok {
		t.Fatal("没有 CREDIT 项时 ok 应为 false")
	}
}

// 模型目录：解析 modelId、名称、上下文窗口，跳过没有 id 的；非 2xx 返回分类好的错误。
func TestListModels(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"The bearer token included in the request is invalid."}`))
			return
		}
		if r.URL.Path != "/ListAvailableModels" || r.URL.Query().Get("origin") != "AI_EDITOR" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"models":[
			{"modelId":"claude-sonnet-5.5","modelName":"Claude Sonnet 5.5","tokenLimits":{"maxInputTokens":1000000,"maxOutputTokens":64000}},
			{"modelId":"grok-4.7"},
			{"modelId":""}
		]}`))
	}))
	defer srv.Close()
	c := NewClient(Options{ManagementBase: srv.URL})
	models, err := c.ListModels(context.Background(), "", Credential{APIKey: "k"})
	if err != nil || len(models) != 2 || models[0].MaxInputTokens != 1000000 || models[0].Name != "Claude Sonnet 5.5" || models[1].ID != "grok-4.7" {
		t.Fatalf("模型目录：%+v %v", models, err)
	}
	fail = true
	_, err = c.ListModels(context.Background(), "", Credential{APIKey: "k"})
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Kind != KindUnauthorized {
		t.Fatalf("错误分类：%v", err)
	}
}

// 控制面端点顺序：欧洲区先 eu-central-1。
func TestManagementRegions(t *testing.T) {
	if r := managementRegions("eu-west-1"); r[0] != "eu-central-1" {
		t.Fatal(r)
	}
	if r := managementRegions(""); r[0] != "us-east-1" {
		t.Fatal(r)
	}
}
