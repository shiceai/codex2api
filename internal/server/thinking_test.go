package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/mockupstream"
)

// 思考过程：Opus 5.5 默认照官方，思考块只给签名；下一轮回传"空文字 + 签名"时网关补回文字交给上游；
// "始终返回思考摘要"打开后带上文字，设置重启后从库加载。
func TestThinkingDisplay(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	mock := mockupstream.Handler()
	capture := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "conversationState") {
			mu.Lock()
			bodies = append(bodies, string(raw))
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		mock.ServeHTTP(w, r)
	})
	svc, st := newTestServiceWith(t, capture)
	srv := httptest.NewServer(svc.Router())
	defer srv.Close()
	auth := importAndKey(t, srv)

	ask := func(messages string) gjson.Result {
		t.Helper()
		body := `{"model":"claude-opus-5-5","max_tokens":100,"thinking":{"type":"adaptive"},"messages":` + messages + `}`
		resp := doReq(t, srv, http.MethodPost, "/v1/messages", auth, body)
		raw := readBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("请求失败：%d %s", resp.StatusCode, raw)
		}
		return gjson.Parse(raw)
	}
	first := ask(`[{"role":"user","content":"hi"}]`)
	block := first.Get("content.0")
	if block.Get("type").String() != "thinking" || block.Get("thinking").String() != "" || block.Get("signature").String() != "mock-signature" {
		t.Fatalf("默认只给签名：%s", first.Raw)
	}

	ask(`[{"role":"user","content":"hi"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"mock-signature"},{"type":"text","text":"Hello."}]},
		{"role":"user","content":"again"}]`)
	mu.Lock()
	last := bodies[len(bodies)-1]
	mu.Unlock()
	if gjson.Get(last, "conversationState.history.1.assistantResponseMessage.reasoningContent.reasoningText.text").String() != "Let me think." {
		t.Fatalf("回传的签名应补回思考文字再交给上游：%s", gjson.Get(last, "conversationState.history"))
	}

	if r := doReq(t, srv, http.MethodPut, "/api/admin/settings/thinking", nil, `{"always_show":true}`); r.StatusCode != http.StatusOK {
		t.Fatalf("保存设置：%d %s", r.StatusCode, readBody(r))
	}
	if got := ask(`[{"role":"user","content":"hi"}]`); got.Get("content.0.thinking").String() != "Let me think." {
		t.Fatalf("始终返回思考摘要时应带文字：%s", got.Raw)
	}

	// 新服务（相当于重启）从库加载。
	other, err := NewService(context.Background(), svc.cfg, st, svc.enc)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	if !other.relay.ShowsThinking() {
		t.Fatal("重启后应从库加载设置")
	}
}
