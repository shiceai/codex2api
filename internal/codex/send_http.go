package codex

// 生成请求的 HTTP 发送：有出口（带代理和 TLS 指纹）时自己写 HTTP/1.1，请求头顺序和大小写照官方 CLI 实抓；没出口时
// （测试、没接指纹）回落到 net/http。实抓见内部文档：HTTP 生成请求的头全小写、顺序固定，Host 和 Content-Length 在最后，
// accept-encoding 是 zstd,gzip；开着 WebSocket 时 version 排第一个，关了不带（见 Send）。

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// httpGenHeaderOrder 是 HTTP 生成请求的请求头顺序（全小写，实抓）；host、content-length 最后由 orderedGenHeaders 补，
// 不在这里。version 只在开着 WebSocket 时有（CLI 连不上 WebSocket 改走 HTTP 时带、排第一个，关了 WebSocket 直接走
// HTTP 时不带；实抓 0.177.1、0.177.3），带不带由 Send 决定。
var httpGenHeaderOrder = []string{
	"version", "x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features", "x-codex-window-id",
	"x-codex-turn-metadata", "x-openai-internal-codex-responses-lite", "x-codex-routing-hint",
	"x-codex-installation-id", "x-client-request-id", "session-id", "thread-id",
	"accept", "content-encoding", "content-type", "authorization", "chatgpt-account-id",
	"originator", "user-agent", "accept-encoding", "cookie",
}

// postGeneration 发生成请求的 HTTP 部分（见 postOrdered）。
func (a *Adapter) postGeneration(ctx context.Context, hc *http.Client, req *upstream.Request, body []byte, h http.Header) (*http.Response, outbound.ConnInfo, error) {
	return a.postOrdered(ctx, hc, req, responsesPath, httpGenHeaderOrder, body, h)
}

// postOrdered 向后端的 path 发 POST。有出口时自己写 HTTP/1.1（请求头按 order 的顺序，见 orderedHeaders），响应按
// Content-Encoding 解压；没出口时回落到 net/http（它自己处理 gzip）。返回的响应体已解压。
func (a *Adapter) postOrdered(ctx context.Context, hc *http.Client, req *upstream.Request, path string, order []string, body []byte, h http.Header) (*http.Response, outbound.ConnInfo, error) {
	u := a.backendURL(path)
	if req.Route == nil {
		return outbound.PostConn(ctx, hc, u, body, func(rh http.Header) {
			for k, v := range h {
				rh[k] = v
			}
		})
	}
	h.Set("Accept-Encoding", "zstd,gzip") // 实抓；自己读响应，按 Content-Encoding 解压
	host := ""
	if pu, err := url.Parse(u); err == nil {
		host = pu.Host
	}
	resp, conn, err := req.Route.PostOrdered(ctx, http.MethodPost, u, body, orderedHeaders(h, order, host, len(body)))
	if err != nil {
		return nil, conn, err
	}
	dec, err := decodeBody(resp.Header.Get("Content-Encoding"), resp.Body)
	if err != nil {
		resp.Body.Close()
		return nil, conn, err
	}
	resp.Body = dec
	return resp, conn, nil
}

// orderedGenHeaders 把 h 整理成 HTTP 生成请求的有序请求头（见 orderedHeaders）。
func orderedGenHeaders(h http.Header, host string, bodyLen int) []outbound.Header {
	return orderedHeaders(h, httpGenHeaderOrder, host, bodyLen)
}

// orderedHeaders 把 h 整理成有序请求头：先按 order 的顺序取存在的头，再把其余转发的头（如 x-openai-subagent）按名字
// 排在 host 前，最后补 host、content-length。名字一律小写。
func orderedHeaders(h http.Header, order []string, host string, bodyLen int) []outbound.Header {
	placed := map[string]bool{"host": true, "content-length": true}
	out := make([]outbound.Header, 0, len(h)+2)
	for _, name := range order {
		placed[name] = true
		if v := h.Get(name); v != "" {
			out = append(out, outbound.Header{Name: name, Value: v})
		}
	}
	var extra []string
	for name := range h {
		if lc := strings.ToLower(name); !placed[lc] {
			extra = append(extra, lc)
		}
	}
	sort.Strings(extra)
	for _, lc := range extra {
		out = append(out, outbound.Header{Name: lc, Value: h.Get(lc)})
	}
	out = append(out, outbound.Header{Name: "host", Value: host})
	out = append(out, outbound.Header{Name: "content-length", Value: strconv.Itoa(bodyLen)})
	return out
}

// decodeBody 按响应的 Content-Encoding 包一层解压（我们 accept 了 zstd、gzip）；没有或认不出时原样返回。关闭时连同
// 底层响应体一起关（底层关闭会关连接）。
func decodeBody(encoding string, body io.ReadCloser) (io.ReadCloser, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return body, nil
	case "gzip":
		gz, err := gzip.NewReader(body)
		if err != nil {
			return nil, err
		}
		return &wrapBody{r: gz, closers: []io.Closer{gz, body}}, nil
	case "zstd":
		d, err := zstd.NewReader(body)
		if err != nil {
			return nil, err
		}
		rc := d.IOReadCloser()
		return &wrapBody{r: rc, closers: []io.Closer{rc, body}}, nil
	default:
		return body, nil
	}
}

// wrapBody 是解压后的响应体：读解压流，关闭时按顺序关解压器和底层响应体。
type wrapBody struct {
	r       io.Reader
	closers []io.Closer
}

func (b *wrapBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *wrapBody) Close() error {
	var err error
	for _, c := range b.closers {
		if e := c.Close(); err == nil {
			err = e
		}
	}
	return err
}
