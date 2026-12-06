package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// Response 是一次生成调用的结果。
// 对 2xx：Body 已转成 Anthropic Messages（流式为 SSE 事件，非流式为完整 JSON）。
// 对非 2xx：Body 是上游原始错误，调用方用 ClassifyError 分类。非流式时流里的错误帧也按非 2xx 返回
// （Status 按错误类型定，Header 带 X-Amzn-Errortype）。
type Response struct {
	Status int
	Proto  string
	Header http.Header
	Body   io.ReadCloser
	// HeaderAt 是收到上游响应头的时间。
	HeaderAt time.Time
	// Usage 只在非流式成功时直接可用；流式用量在流读完后由 StreamUsage 提供。联网搜索（见 Client.WebSearch）流式也直接给。
	Usage *Usage
	// SearchResults 是联网搜索回给客户端的结果条数，不是搜索时为 0。
	SearchResults int
	stream        *eventReader
}

// FirstTokenAt 返回流式响应第一个内容事件被读到的时间；非流式或还没有内容时为零值。
func (r *Response) FirstTokenAt() time.Time {
	if r.stream == nil {
		return time.Time{}
	}
	return r.stream.asm.firstAt
}

// LastRead 返回流式响应最近一次从上游读到数据的时间，非流式返回零值。
func (r *Response) LastRead() time.Time {
	if r.stream == nil {
		return time.Time{}
	}
	return time.Unix(0, r.stream.lastRead.Load())
}

// MaxGap 返回流式响应两次从上游读到数据之间的最长间隔（从收到响应头算起，含最后一帧到流结束或断开），非流式返回 0。
// Kiro 把工具调用里很长的参数值生成完才一起发，写大文件时上游几分钟没有数据，这个间隔用来定空闲超时。
func (r *Response) MaxGap() time.Duration {
	if r.stream == nil {
		return 0
	}
	return time.Duration(r.stream.maxGap.Load())
}

// StreamError 返回流式响应中途上游推来的错误，没有时（或非流式）为 nil。要在读取结束后、和读取同一个协程里调用。
func (r *Response) StreamError() *StreamError {
	if r.stream == nil {
		return nil
	}
	return r.stream.asm.err
}

// StreamReadError 返回流式响应读上游时遇到的错误（连接断开、请求被取消等），正常结束、上游推来错误帧（见 StreamError）、
// 还没读到错误或非流式时为 nil。要在读取结束后、和读取同一个协程里调用。
func (r *Response) StreamReadError() error {
	if r.stream == nil || r.stream.asm.err != nil || errors.Is(r.stream.err, io.EOF) {
		return nil
	}
	return r.stream.err
}

// StreamUsage 在流式响应正常读完后返回用量；非流式、没读完或出错时为 nil。
func (r *Response) StreamUsage() *Usage {
	if r.stream == nil {
		return nil
	}
	return r.stream.usage
}

// NotSentError 表示请求没发到上游就失败了：连不上代理或上游、TLS 握手失败或超时、发送中途断开。上游没收到完整的请求，
// 不会生成也不会扣 credit，重发是安全的。Error 和原错误相同，errors.As 能取到里面的原错误（如 ProxyError）。
type NotSentError struct {
	Err error
}

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

// IsNotSent 报告错误是不是请求没发到上游就失败了（见 NotSentError）。
func IsNotSent(err error) bool {
	var ne *NotSentError
	return errors.As(err, &ne)
}

// Generate 向 Kiro 发送生成请求（上游总是返回 event-stream），按 stream 转成流式或非流式的 Messages 响应。
// proxy 是账号绑定的代理（空为直连）。拿到上游响应（含非 2xx）就返回，交给调用方分类；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError。
func (c *Client) Generate(ctx context.Context, proxy string, cred Credential, req *Request, stream bool) (*Response, error) {
	rt, err := c.route(proxy)
	if err != nil {
		return nil, err
	}
	body, err := req.MarshalBody()
	if err != nil {
		return nil, err
	}
	resp, err := sendData(ctx, rt.data, c.runtimeURL(cred.region())+"/", body, func(h http.Header) { c.setDataHeaders(h, cred) })
	if err != nil {
		return nil, err
	}
	out := &Response{Status: resp.StatusCode, Proto: resp.Proto, Header: resp.Header, Body: resp.Body, HeaderAt: time.Now()}
	if resp.StatusCode/100 != 2 {
		return out, nil
	}
	if stream {
		out.stream = newEventReader(resp.Body, req)
		out.Body = out.stream
		return out, nil
	}
	defer resp.Body.Close()
	asm := newAssembler(req, nil)
	fr := newFrameReader(resp.Body)
	for {
		f, err := fr.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !asm.handle(f) {
			// 流里的错误：按非 2xx 交给调用方分类。
			h := http.Header{}
			h.Set("Content-Type", "application/json")
			h.Set("X-Amzn-Errortype", asm.err.Type)
			raw := []byte(asm.err.Raw)
			return &Response{Status: asm.err.Status, Proto: resp.Proto, Header: h, Body: io.NopCloser(bytes.NewReader(raw)), HeaderAt: out.HeaderAt}, nil
		}
	}
	usage := asm.finish()
	raw, err := json.Marshal(asm.message(usage))
	if err != nil {
		return nil, err
	}
	out.Body = io.NopCloser(bytes.NewReader(raw))
	out.Usage = &usage
	out.Header = resp.Header.Clone()
	out.Header.Set("Content-Type", "application/json")
	return out, nil
}

// sendData 向数据面 POST 一个请求，请求头由 setHeaders 设置。拿到响应（含非 2xx）就返回；连不上时返回 error，
// 请求没完整发出去时包成 NotSentError：请求整个写完（HTTP/1 写完请求体、HTTP/2 发出结束标记）才算发到了上游，
// 之前失败的（包括写到一半）上游不会处理。
func sendData(ctx context.Context, hc *http.Client, url string, body []byte, setHeaders func(http.Header)) (*http.Response, error) {
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(true)
			}
		},
	})
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	setHeaders(hreq.Header)
	resp, err := hc.Do(hreq)
	if err != nil && !sent.Load() {
		return nil, &NotSentError{Err: err}
	}
	return resp, err
}

// eventReader 把上游的 event-stream 逐帧转成 Messages 的 SSE 事件。遇到错误帧时先交出已经转好的内容，
// 再返回 *StreamError；之后的读取都返回它。
type eventReader struct {
	src      io.ReadCloser
	frames   *frameReader
	asm      *assembler
	buf      bytes.Buffer
	err      error
	usage    *Usage
	lastRead atomic.Int64
	maxGap   atomic.Int64 // 两次读到上游数据之间的最长间隔（纳秒），见 Response.MaxGap
}

func newEventReader(src io.ReadCloser, req *Request) *eventReader {
	r := &eventReader{src: src, frames: newFrameReader(src)}
	r.asm = newAssembler(req, func(name string, data any) { sseEvent(&r.buf, name, data) })
	r.lastRead.Store(time.Now().UnixNano())
	return r
}

func (r *eventReader) Read(p []byte) (int, error) {
	for r.buf.Len() == 0 && r.err == nil {
		f, err := r.frames.next()
		now := time.Now().UnixNano()
		if gap := now - r.lastRead.Swap(now); gap > r.maxGap.Load() {
			r.maxGap.Store(gap)
		}
		switch {
		case errors.Is(err, io.EOF):
			u := r.asm.finish()
			r.usage = &u
			r.err = io.EOF
		case err != nil:
			r.err = err
		case !r.asm.handle(f):
			r.err = r.asm.err
		}
	}
	if r.buf.Len() > 0 {
		return r.buf.Read(p)
	}
	return 0, r.err
}

func (r *eventReader) Close() error { return r.src.Close() }
