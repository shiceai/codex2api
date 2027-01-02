package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 推理条目：own 是上游签发的，foreign 是别处来的，bare 有 ID、没有加密内容（bareText 另带明文）。
const (
	own      = `{"type":"reasoning","id":"rs_own","summary":[],"encrypted_content":"gAAAAown"}`
	foreign  = `{"type":"reasoning","id":"rs_foreign","summary":[],"encrypted_content":"67664abc01-0"}`
	bare     = `{"type":"reasoning","id":"rs_bare","summary":[]}`
	bareText = `{"type":"reasoning","id":"rs_text","summary":[],"content":[{"type":"reasoning_text","text":"x"}]}`
	call1    = `{"type":"function_call","id":"fc_1","call_id":"c1","name":"f","arguments":"{}"}`
	output1  = `{"type":"function_call_output","call_id":"c1","output":"ok"}`
)

// reasoningError 照线上见过的样子拒绝上游认不出的推理条目，返回状态码和错误对象；都认得时状态码为 0。
func reasoningError(body map[string]any) (int, string) {
	items, _ := body["input"].([]any)
	for _, it := range items {
		item, _ := it.(map[string]any)
		if item["type"] != "reasoning" {
			continue
		}
		enc, _ := item["encrypted_content"].(string)
		content, _ := item["content"].([]any)
		switch {
		case enc == "" && len(content) > 0:
			return http.StatusBadRequest, `{"type":"invalid_request_error","code":"array_above_max_length","message":"Invalid 'input[0].content': array too long."}`
		case enc == "" && item["id"] != nil:
			return http.StatusNotFound, `{"type":"invalid_request_error","message":"Item with id 'rs_x' not found. Items are not persisted when ` + "`store`" + ` is set to false."}`
		case enc != "" && !strings.HasPrefix(enc, "gAAAA"), enc == "gAAAAbad":
			return http.StatusBadRequest, `{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}`
		}
	}
	return 0, ""
}

// inputIDs 是请求体 input 里各条目的 ID（没有时是类型）。
func inputIDs(body map[string]any) []string {
	var out []string
	items, _ := body["input"].([]any)
	for _, it := range items {
		item := it.(map[string]any)
		if id, ok := item["id"].(string); ok {
			out = append(out, id)
		} else {
			out = append(out, item["type"].(string))
		}
	}
	return out
}

// 历史里上游认不出的推理条目：没有加密内容的发送前去掉；加密内容被拒时去掉不是上游签发的、改走 HTTP 重发一次，分不出
// 是哪条时全部去掉。正文、工具调用和上游签发的推理留着。开关关着时原样转发、错误照常交给执行层。
func TestRepairReasoning(t *testing.T) {
	bad := strings.Replace(own, "gAAAAown", "gAAAAbad", 1)
	for _, c := range []struct {
		name    string
		ws, off bool
		input   []string
		frames  int // 收到的 WebSocket 帧数
		posts   int // 收到的 HTTP 请求数
		sent    []string
		status  int // 最后的状态码，0 表示成功
		code    string
	}{
		{name: "正常的对话不受影响", ws: true, input: []string{user1, own, call1, output1}, frames: 1,
			sent: []string{"message", "rs_own", "fc_1", "function_call_output"}},
		{name: "没有加密内容的去掉", ws: true, input: []string{user1, bare, bareText, call1, output1}, frames: 1,
			sent: []string{"message", "fc_1", "function_call_output"}},
		{name: "加密内容被拒后重发", ws: true, input: []string{user1, foreign, call1, output1, own}, frames: 1, posts: 1,
			sent: []string{"message", "fc_1", "function_call_output", "rs_own"}},
		{name: "两种都有", ws: true, input: []string{user1, bare, foreign, own, user2}, frames: 1, posts: 1,
			sent: []string{"message", "rs_own", "message"}},
		{name: "分不出时全部去掉", ws: true, input: []string{user1, bad, own, user2}, frames: 1, posts: 1,
			sent: []string{"message", "message"}},
		{name: "只重发一次", ws: true, input: []string{user1, foreign, bad, user2}, frames: 1, posts: 1,
			sent: []string{"message", "rs_own", "message"}, status: 400, code: encryptedRejectedCode},
		{name: "HTTP 没有加密内容的去掉", input: []string{user1, bare, user2}, posts: 1, sent: []string{"message", "message"}},
		{name: "HTTP 被拒后重发", input: []string{user1, foreign, own, user2}, posts: 2, sent: []string{"message", "rs_own", "message"}},
		{name: "HTTP 只重发一次", input: []string{user1, foreign, bad, user2}, posts: 2, sent: []string{"message", "rs_own", "message"},
			status: 400, code: encryptedRejectedCode},
		{name: "关着时不去掉", ws: true, off: true, input: []string{user1, bare, user2}, frames: 1,
			sent: []string{"message", "rs_bare", "message"}, status: 404},
		{name: "关着时不重发", ws: true, off: true, input: []string{user1, foreign, user2}, frames: 1,
			sent: []string{"message", "rs_foreign", "message"}, status: 400, code: encryptedRejectedCode},
		{name: "HTTP 关着时不重发", off: true, input: []string{user1, foreign, user2}, posts: 1,
			sent: []string{"message", "rs_foreign", "message"}, status: 400, code: encryptedRejectedCode},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &wsBackend{strict: true}
			a, hc := newWSAdapter(t, f)
			req := wsRequest("c", "["+strings.Join(c.input, ",")+"]", nil)
			req.WebSocket, req.RepairReasoning = c.ws, !c.off
			call, err := a.Send(context.Background(), hc, wsAccount, "at", req)
			if err != nil {
				t.Fatal(err)
			}
			defer call.Body.Close()
			raw, err := io.ReadAll(call.Body)
			status, reason := 0, ""
			var se *upstream.StreamError
			switch {
			case errors.As(err, &se):
				status, reason = se.Status, se.Reason
			case err != nil:
				t.Fatal(err)
			case call.Status/100 != 2:
				// 读过的错误体要完整地交给执行层。
				fl := a.Classify(call.Status, call.Header, raw, a.clock())
				status, reason = fl.Status, fl.Reason
			}
			if status != c.status || (c.code != "" && reason != c.code) {
				t.Fatalf("结果应是 %d %s，实际 %d %s", c.status, c.code, status, reason)
			}
			if len(f.frames) != c.frames || len(f.posts) != c.posts {
				t.Fatalf("应发 %d 帧、%d 次 HTTP，实际 %d、%d", c.frames, c.posts, len(f.frames), len(f.posts))
			}
			received := f.frames
			if c.posts > 0 {
				received = f.postBodies
			}
			if got := inputIDs(received[len(received)-1]); !slices.Equal(got, c.sent) {
				t.Fatalf("最后发出的条目应是 %v，实际 %v", c.sent, got)
			}
			// 用量详情、失败摘要用的是最后发出的那份。
			var sent map[string]any
			if err := json.Unmarshal(call.Sent, &sent); err != nil || !slices.Equal(inputIDs(sent), c.sent) {
				t.Fatalf("Sent 应是最后发出的请求体：%v %s", err, call.Sent)
			}
		})
	}
}

// 没有加密内容的推理每轮都一样去掉：同一条连接上照样认得出历史、能增量续接。store 为 true 时不动。
func TestRepairReasoningContinues(t *testing.T) {
	f := &wsBackend{strict: true}
	a, hc := newWSAdapter(t, f)
	for _, input := range []string{"[" + bare + "," + user1 + "]", "[" + bare + "," + user1 + "," + echo1 + "," + user2 + "]"} {
		req := wsRequest("c", input, nil)
		req.RepairReasoning = true
		call, err := a.Send(context.Background(), hc, wsAccount, "at", req)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, call)
	}
	if len(f.frames) != 2 || f.frames[1]["previous_response_id"] != "resp_1" || len(f.frames[1]["input"].([]any)) != 1 {
		t.Fatalf("第二轮应增量续接：%v", f.frames)
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(`{"store":true,"input":[`+bare+`]}`), &body); err != nil {
		t.Fatal(err)
	}
	if n := dropBareReasoning(body); n != 0 || len(body["input"].([]any)) != 1 {
		t.Fatalf("store 为 true 时不应去掉：%d %v", n, body)
	}
}
