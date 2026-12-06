package server

import (
	"bytes"
	"errors"
	"net/http"
	"sync"
	"time"
)

// pingInterval 是流式响应里客户端多久没收到数据就补一个 ping 事件（官方的流式响应里也有）。客户端可能几分钟收不到数据：
// Kiro 把工具调用里很长的参数值生成完才一起发；不返回思考文字时（如 Opus 5.5 的默认）思考期间网关没有东西可写。
// 不补的话客户端或中间的反代（如 nginx 默认 60 秒）可能按空闲先断开。
var pingInterval = 15 * time.Second

// errClientGone 是写客户端已经失败（客户端断开）后再写时返回的错误。
var errClientGone = errors.New("client connection closed")

// anthropicPing 是 Messages 流式响应里的 ping 事件。
var anthropicPing = []byte("event: ping\ndata: {\"type\": \"ping\"}\n\n")

// commentPing 是 OpenAI、Gemini 格式的流式响应里补的 ping：SSE 注释行，客户端按规范忽略（这两种格式里没有 ping 事件）。
var commentPing = []byte(": ping\n\n")

// sseWriter 把 SSE 逐块写给客户端，每块立即 flush；客户端超过 pingInterval 没收到数据时由后台协程补 ping。
// 只在已经开始输出（执行层返回前已经取到第一个事件，之前还能换号）、且已写的内容停在事件边界（空行结尾）时补，
// 不插进事件中间。
// 写客户端都在锁里，后台协程和转发协程不会同时写。
type sseWriter struct {
	mu       sync.Mutex
	w        http.ResponseWriter
	ping     []byte
	last     time.Time // 最近一次写给客户端的时间
	started  bool      // 已经写过内容
	boundary bool      // 已写的内容停在事件边界
	failed   bool      // 写客户端失败（客户端断开），之后不再写

	stop chan struct{}
	done chan struct{}
}

// newSSEWriter 写 SSE 响应头和 200，启动补 ping 的后台协程。用完要调 Close。
func newSSEWriter(w http.ResponseWriter, ping []byte) *sseWriter {
	startSSE(w)
	s := &sseWriter{w: w, ping: ping, last: time.Now(), stop: make(chan struct{}), done: make(chan struct{})}
	go s.keepAlive()
	return s
}

func (s *sseWriter) keepAlive() {
	defer close(s.done)
	t := time.NewTicker(max(pingInterval/15, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			s.mu.Lock()
			if s.started && s.boundary && !s.failed && now.Sub(s.last) >= pingInterval {
				s.writeLocked(s.ping)
			}
			s.mu.Unlock()
		}
	}
}

// Write 写一块 SSE 输出，客户端断开时返回错误。
func (s *sseWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return 0, errClientGone
	}
	if err := s.writeLocked(p); err != nil {
		return 0, err
	}
	s.started = true
	s.boundary = bytes.HasSuffix(p, []byte("\n\n"))
	return len(p), nil
}

func (s *sseWriter) writeLocked(p []byte) error {
	if _, err := s.w.Write(p); err != nil {
		s.failed = true
		return err
	}
	flush(s.w)
	s.last = time.Now()
	return nil
}

// Close 停掉补 ping 的协程并等它退出：处理函数返回后不能再写 ResponseWriter。
func (s *sseWriter) Close() {
	close(s.stop)
	<-s.done
}
