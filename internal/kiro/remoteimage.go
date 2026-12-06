package kiro

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 远程图片内联：客户端用图片地址（Messages 的 url 来源，OpenAI 的 image_url 等转过来的也是它）时，Kiro 只收内联的
// 图片数据，默认换成一句说明文字（见 toKiroImage）；管理端开启后由网关下载下来，换成 base64 来源再转换。
//
// 下载客户端给的地址有 SSRF 风险（可能指向内网、云元数据地址），所以严格限制：只连解析出的公网 IP、按 IP 直连
// （TLS 仍按域名校验），只走 80、443 端口，限制张数、合计大小、跳转次数和总时长。

const (
	maxRemoteImages     = 8
	maxRemoteImageBytes = 10 << 20 // 一次请求所有图片合计上限
	remoteImageTimeout  = 20 * time.Second
	maxImageRedirects   = 4
)

// RemoteImageError 是下载图片失败的客户端可见错误，只带通用说明，不含地址或响应内容。
type RemoteImageError struct{ msg string }

func (e *RemoteImageError) Error() string { return e.msg }

func imageErr(msg string) *RemoteImageError { return &RemoteImageError{msg: msg} }

// InlineRemoteImages 把请求里 http(s) 地址的图片（用户消息里的和工具结果里的）下载后换成 base64 来源，返回下载的张数，
// 原地改 req。同一个地址只下载一次，张数和大小按不同的地址算。失败返回 *RemoteImageError（客户端可见）。
func InlineRemoteImages(ctx context.Context, req *MessagesRequest) (int, error) {
	targets, commit := collectImageTargets(req)
	if len(targets) == 0 {
		return 0, nil
	}
	var urls []string
	fetched := map[string]*Source{}
	for _, t := range targets {
		if _, ok := fetched[t.URL]; !ok {
			fetched[t.URL] = nil
			urls = append(urls, t.URL)
		}
	}
	if len(urls) > maxRemoteImages {
		return 0, imageErr(fmt.Sprintf("at most %d remote images are allowed per request", maxRemoteImages))
	}
	ctx, cancel := context.WithTimeout(ctx, remoteImageTimeout)
	defer cancel()
	client := imageClientFactory()
	remaining := int64(maxRemoteImageBytes)
	for _, u := range urls {
		src, n, err := downloadImage(ctx, client, u, remaining)
		if err != nil {
			return 0, err
		}
		remaining -= n
		fetched[u] = src
	}
	for _, t := range targets {
		*t = *fetched[t.URL]
	}
	if err := commit(); err != nil {
		return 0, err
	}
	return len(urls), nil
}

// collectImageTargets 找出用户消息里来源是 http(s) 地址的图片，返回它们的来源（原地改）；工具结果的内容是原始 JSON，
// 先解出来，commit 把改过的写回去。
func collectImageTargets(req *MessagesRequest) ([]*Source, func() error) {
	var targets []*Source
	var rewrites []func() error
	for i := range req.Messages {
		m := &req.Messages[i]
		if m.Role != "user" {
			continue
		}
		for j := range m.Content {
			b := &m.Content[j]
			switch b.Type {
			case "image":
				if remoteSource(b.Source) {
					targets = append(targets, b.Source)
				}
			case "tool_result":
				blocks, err := decodeContent(b.ResultContent)
				if err != nil {
					continue
				}
				n := len(targets)
				for k := range blocks {
					if blocks[k].Type == "image" && remoteSource(blocks[k].Source) {
						targets = append(targets, blocks[k].Source)
					}
				}
				if len(targets) > n {
					rewrites = append(rewrites, func() error {
						raw, err := json.Marshal(blocks)
						if err != nil {
							return err
						}
						b.ResultContent = raw
						return nil
					})
				}
			}
		}
	}
	return targets, func() error {
		for _, fn := range rewrites {
			if err := fn(); err != nil {
				return err
			}
		}
		return nil
	}
}

func remoteSource(src *Source) bool {
	if src == nil || src.Type != "url" {
		return false
	}
	l := strings.ToLower(src.URL)
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}

// imageClientFactory 构造下载图片用的 HTTP 客户端；测试里换成不带 SSRF 限制、指向本地假服务器的客户端。
var imageClientFactory = newImageClient

// newImageClient 构造只连公网 IP 的 HTTP 客户端：自定义拨号在解析后校验 IP，并按 IP 直连（避免 DNS 重绑定）。
// 不走环境变量里的代理：代理会替我们连目标地址，拨号时的校验就管不到了。
func newImageClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return safeDial(ctx, dialer, network, addr)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   remoteImageTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxImageRedirects {
				return imageErr("image URL returned too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return imageErr("image URL redirected to a non-HTTP scheme")
			}
			return nil
		},
	}
}

// safeDial 解析目标域名，要求解析出的所有 IP 都是公网地址，再按 IP 直连（TLS SNI 仍用原域名，由 Transport 处理）。
// 跳转后的地址也经过这里。
func safeDial(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, imageErr("invalid image host")
	}
	if port != "80" && port != "443" {
		return nil, imageErr("image URL must use the default HTTP or HTTPS port")
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, imageErr("could not resolve the image host")
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, imageErr("image URL must resolve to a public IP address")
		}
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// isPublicIP 判断是否公网单播地址：排除环回、私网、链路本地、组播、CGNAT、文档、基准测试等保留段。
func isPublicIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127: // CGNAT 100.64.0.0/10
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0: // 192.0.0.0/24
			return false
		case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 2: // 192.0.2.0/24 文档
			return false
		case ip4[0] == 198 && ip4[1] == 51 && ip4[2] == 100: // 198.51.100.0/24 文档
			return false
		case ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113: // 203.0.113.0/24 文档
			return false
		case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19): // 198.18.0.0/15 基准测试
			return false
		case ip4[0] >= 224: // 组播、保留
			return false
		}
		return true
	}
	// IPv6：必须在全局单播 2000::/3，排除 6to4、Teredo。
	if ip[0]&0xe0 != 0x20 {
		return false
	}
	if ip[0] == 0x20 && ip[1] == 0x02 { // 2002::/16 6to4
		return false
	}
	if ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x00 && ip[3] == 0x00 { // 2001:0000::/32 Teredo
		return false
	}
	return true
}

// downloadImage 下载一张图片，返回 base64 来源和字节数；budget 是这次请求还能下载的字节数。
func downloadImage(ctx context.Context, client *http.Client, rawURL string, budget int64) (*Source, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, imageErr("invalid image URL")
	}
	if req.URL.User != nil {
		return nil, 0, imageErr("image URL must not contain credentials")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Accept", "image/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, asImageError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, imageErr("image URL did not return a successful response")
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(strings.TrimSpace(ce), "identity") {
		return nil, 0, imageErr("image URL returned an unsupported content encoding")
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if v, e := strconv.ParseInt(cl, 10, 64); e == nil && v > budget {
			return nil, 0, imageErr("remote images exceed the size limit for this request")
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, budget+1))
	if err != nil {
		return nil, 0, asImageError(err)
	}
	if int64(len(data)) > budget {
		return nil, 0, imageErr("remote images exceed the size limit for this request")
	}
	mime, ok := sniffImageMime(data)
	if !ok {
		return nil, 0, imageErr("image URL did not return a supported image (JPEG, PNG, GIF or WebP)")
	}
	return &Source{Type: "base64", MediaType: mime, Data: base64.StdEncoding.EncodeToString(data)}, int64(len(data)), nil
}

// asImageError 把下载过程中的错误转成客户端可见错误：已是 RemoteImageError（拨号、跳转的校验）时保留，否则给通用说明。
func asImageError(err error) error {
	var rie *RemoteImageError
	if errors.As(err, &rie) {
		return rie
	}
	return imageErr("could not download the image URL; check that it is publicly accessible")
}

// sniffImageMime 按文件头识别图片类型，只放行 Kiro 支持的格式（见 toKiroImage）。
func sniffImageMime(data []byte) (string, bool) {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png", true
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif", true
	}
	return "", false
}
