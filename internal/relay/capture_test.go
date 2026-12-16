package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// captureBody 是带各种内容的 Responses 请求：系统提示、一条带图片（base64）和文件（文件 ID）的用户消息、助手回复、
// 工具调用和结果，两个函数工具和一个内置工具，生成参数。
func captureBody() []byte {
	return []byte(`{"model":"mock-standard","instructions":"你是助手","max_output_tokens":1024,"reasoning":{"effort":"high"},
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"看看这张图"},
				{"type":"input_image","image_url":"data:image/png;base64,AAAAAAAA"},
				{"type":"input_file","file_id":"file_1"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好的"}]},
			{"type":"function_call","call_id":"t1","name":"f","arguments":"{}"},
			{"type":"function_call_output","call_id":"t1","output":"ok"}],
		"tools":[{"type":"function","name":"f","parameters":{"type":"object"}},{"type":"function","name":"g","parameters":{"type":"object"}},
			{"type":"web_search"}]}`)
}

// 上游返回错误：用量详情里有请求的结构摘要（不含文字）和上游错误原文；没开保存正文时不存、不标。
func TestFailureRecordsRequestSummary(t *testing.T) {
	e := newEnv(t, "a")
	e.up.Script("a", mockupstream.BadRequest)
	ctx := logx.WithRequestID(context.Background(), "req-summary")
	if _, err := e.relay.Generate(ctx, Request{Body: captureBody(), Model: standard}); err == nil {
		t.Fatal("应失败")
	}
	_, d := e.usageByRequest("req-summary")
	s := d.Request
	if s == nil {
		t.Fatal("失败的请求应有结构摘要")
	}
	// 文字：看看这张图（5）、好的（2）、工具调用的参数 {}（2）、工具结果 ok（2）。
	if s.Bytes <= 0 || s.Turns != 4 || s.Roles["user"] != 1 || s.Roles["assistant"] != 1 || s.TextChars != 11 || s.SystemChars != 4 ||
		s.FunctionCalls != 1 || s.FunctionResponses != 1 || s.Tools != 2 || len(s.OtherTools) != 1 || s.OtherTools[0] != "web_search" {
		t.Fatalf("摘要的计数不对：%+v", s)
	}
	if len(s.Items) != 3 || s.Items["message"] != 2 || s.Items["function_call"] != 1 || s.Items["function_call_output"] != 1 {
		t.Fatalf("条目按类型计数不对：%+v", s.Items)
	}
	if s.Sent != nil {
		t.Fatalf("不是增量续接时不记发出的部分：%+v", s.Sent)
	}
	if len(s.Media) != 2 || s.Media[0].MimeType != "application/octet-stream" || s.Media[0].Files != 1 ||
		s.Media[1].MimeType != "image/png" || s.Media[1].Count != 1 || s.Media[1].Bytes != 6 {
		t.Fatalf("媒体按类型汇总不对：%+v", s.Media)
	}
	if s.Generation["max_output_tokens"] != float64(1024) || s.Generation["effort"] != "high" {
		t.Fatalf("生成参数应保留关键字段：%+v", s.Generation)
	}
	if d.Error == nil || !strings.Contains(d.Error.Raw, "Improperly formed request") {
		t.Fatalf("应记上游错误原文：%+v", d.Error)
	}
	if d.RequestBody != "" {
		t.Fatalf("没开保存正文时不应标记：%q", d.RequestBody)
	}
	if _, _, err := e.store.RequestBody(context.Background(), "req-summary"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("没开保存正文时不应存：%v", err)
	}
}

// 开了保存正文：失败请求把发给上游的请求体（适配改写后的）压缩存下，用量详情标 saved；成功的请求不存、不记摘要。
func TestRequestCaptureSavesFailedBody(t *testing.T) {
	e := newEnv(t, "a")
	e.relay.SetRequestCapture(true)
	e.up.Script("a", mockupstream.BadRequest)
	ctx := logx.WithRequestID(context.Background(), "req-capture")
	if _, err := e.relay.Generate(ctx, Request{Body: captureBody(), Model: standard}); err == nil {
		t.Fatal("应失败")
	}
	resp, err := e.relay.Generate(logx.WithRequestID(context.Background(), "req-ok"), Request{Body: captureBody(), Model: standard})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()

	// usageByRequest 先关闭 relay：用量记录和排队的正文都写完。
	_, d := e.usageByRequest("req-capture")
	if d.RequestBody != store.RequestBodySaved {
		t.Fatalf("应标记已保存：%q", d.RequestBody)
	}
	gz, size, err := e.store.RequestBody(context.Background(), "req-capture")
	if err != nil {
		t.Fatalf("应存下正文：%v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	if int64(len(raw)) != size || !strings.Contains(string(raw), `"stream":true`) || !strings.Contains(string(raw), "看看这张图") {
		t.Fatalf("存的应是发给上游的完整请求体：%d/%d %.200s", len(raw), size, raw)
	}

	_, d = e.usageByRequest("req-ok")
	if d.Request != nil || d.RequestBody != "" {
		t.Fatalf("成功的请求不记摘要、不存正文：%+v %q", d.Request, d.RequestBody)
	}
	if _, _, err := e.store.RequestBody(context.Background(), "req-ok"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("成功的请求不应存正文：%v", err)
	}
}

// 限速：每分钟最多 CapturePerMinute 条，超出的跳过，过了一分钟恢复；排队满也跳过；没开时什么都不做。
func TestCaptureRateLimitAndQueue(t *testing.T) {
	c := &capturer{queue: make(chan captureJob, 100), done: make(chan struct{})}
	now := time.Now()
	if got := c.offer("r", []byte("x"), now); got != "" {
		t.Fatalf("没开时应返回空：%q", got)
	}
	c.enabled.Store(true)
	for i := range CapturePerMinute {
		if got := c.offer("r", []byte("x"), now.Add(time.Duration(i)*time.Second)); got != store.RequestBodySaved {
			t.Fatalf("第 %d 条应保存：%q", i+1, got)
		}
	}
	if got := c.offer("r", []byte("x"), now.Add(30*time.Second)); got != store.RequestBodySkipped {
		t.Fatalf("一分钟内超过 %d 条应跳过：%q", CapturePerMinute, got)
	}
	if got := c.offer("r", []byte("x"), now.Add(61*time.Second)); got != store.RequestBodySaved {
		t.Fatalf("最早的过了一分钟后应恢复：%q", got)
	}

	full := &capturer{queue: make(chan captureJob, 1), done: make(chan struct{})}
	full.enabled.Store(true)
	if full.offer("r1", []byte("x"), now) != store.RequestBodySaved || full.offer("r2", []byte("x"), now) != store.RequestBodySkipped {
		t.Fatal("排队满时应跳过")
	}
}

// 工具结果是内容数组时：文字计进字数，图片按媒体类型计（不把 base64 原文当文字）。
func TestRequestSummaryToolOutputContent(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"custom_tool_call_output","call_id":"t1","output":[{"type":"input_text","text":"截图"},
			{"type":"input_image","image_url":"data:image/png;base64,AAAAAAAA"}]},
		{"type":"function_call_output","call_id":"t2","output":"ok"}]}`)
	s := summarizeRequest(body, len(body))
	if s.FunctionResponses != 2 || s.TextChars != 4 || len(s.Media) != 1 || s.Media[0].MimeType != "image/png" ||
		s.Media[0].Count != 1 || s.Media[0].Bytes != 6 {
		t.Fatalf("工具结果的摘要不对：%+v", s)
	}
}

// 增量续接：摘要是完整的对话，另记实际发出的部分（只有新增的输入）；字节数都是发出的。
func TestRequestSummaryIncremental(t *testing.T) {
	full := []byte(`{"input":[{"role":"user","content":"hi"},
		{"type":"reasoning","summary":[],"encrypted_content":"x"},
		{"type":"function_call","call_id":"t1","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"t1","output":"ok"}]}`)
	sent := []byte(`{"type":"response.create","previous_response_id":"resp_1",
		"input":[{"type":"function_call_output","call_id":"t1","output":"ok"}]}`)
	s := requestSummary(full, &upstream.Call{Incremental: true, Sent: sent})
	if s.Turns != 4 || s.Items["reasoning"] != 1 || s.Items["message"] != 1 || s.Bytes != len(sent) {
		t.Fatalf("完整对话的摘要不对：%+v", s)
	}
	if s.Sent == nil || s.Sent.Turns != 1 || len(s.Sent.Items) != 1 || s.Sent.Items["function_call_output"] != 1 || s.Sent.Bytes != len(sent) {
		t.Fatalf("发出部分的摘要不对：%+v", s.Sent)
	}
	if s := requestSummary(full, &upstream.Call{Sent: full}); s.Sent != nil {
		t.Fatalf("不是增量续接时不记发出的部分：%+v", s.Sent)
	}
}
