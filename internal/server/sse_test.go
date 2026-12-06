package server

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 上游没数据时补 ping（SSE 注释行）：开始输出前不补（第一个事件之前还能换号），停在事件中间时不补，
// 事件写完后客户端超过 pingInterval 没收到数据就补；正常的数据照原样转发。
func TestStreamResponsesPing(t *testing.T) {
	old := pingInterval
	pingInterval = 30 * time.Millisecond
	t.Cleanup(func() { pingInterval = old })

	pr, pw := io.Pipe()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		streamResponses(rec, pr)
		close(done)
	}()
	wait := func() { time.Sleep(150 * time.Millisecond) }

	wait() // 还没有任何输出：不补
	start := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"
	_, _ = pw.Write([]byte(start))
	wait() // 事件写完后空闲：补
	_, _ = pw.Write([]byte("event: response.output_text.delta\ndata: {\"type\":"))
	wait() // 停在事件中间：不补
	_, _ = pw.Write([]byte("\"response.output_text.delta\"}\n\n"))
	_ = pw.Close()
	<-done

	body := rec.Body.String()
	if !strings.HasPrefix(body, start) {
		t.Fatalf("开始输出前不该补 ping：\n%s", body)
	}
	parts := strings.SplitN(body[len(start):], "event: response.output_text.delta", 2)
	if len(parts) != 2 {
		t.Fatalf("输出不完整：\n%s", body)
	}
	if !strings.Contains(parts[0], string(commentPing)) || strings.Trim(strings.ReplaceAll(parts[0], string(commentPing), ""), "\n") != "" {
		t.Fatalf("response.created 之后、下一个事件之前应只有 ping：%q", parts[0])
	}
	if strings.Contains(parts[1], "ping") {
		t.Fatalf("ping 插进了事件中间：%q", parts[1])
	}
}
