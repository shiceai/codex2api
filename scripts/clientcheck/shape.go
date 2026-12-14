package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// 几轮实抓（见 capture.sh）各取什么：
//   - hello：只记握手，CLI 走默认 TLS，取 chatgpt.com 的第一条握手（Linux 上 HTTP 的 OpenSSL 握手）；
//   - ws：解密、开着 WebSocket，取 WebSocket 握手（连同这条连接的 rustls 握手）、连不上 WebSocket 后改走 HTTP 的生成
//     请求、模型目录请求；
//   - http：解密、关了 WebSocket，取直接走 HTTP 的生成请求；
//   - refresh：解密、令牌已过期，取令牌刷新请求。
//
// 解密时 CLI 设了 CODEX_CA_CERTIFICATE，HTTP 会改用 rustls，所以 HTTP 的握手只从 hello 那轮取；WebSocket 本来就是
// rustls，信任的根证书不进 ClientHello，解密时的握手和直连相同（0.177.1 实抓逐项核对过）。
const (
	responsesPath = "/backend-api/codex/responses"
	modelsPath    = "/backend-api/codex/models"
)

func runShape(args []string) error {
	fs := flag.NewFlagSet("shape", flag.ExitOnError)
	version := fs.String("version", "", "CLI 版本：取值里的版本号换成标记")
	helloRun := fs.String("hello", "", "只记握手那轮的记录")
	wsRun := fs.String("ws", "", "开着 WebSocket 那轮的记录")
	httpRun := fs.String("http", "", "关了 WebSocket 那轮的记录")
	refreshRun := fs.String("refresh", "", "令牌过期那轮的记录")
	_ = fs.Parse(args)
	if *version == "" || *helloRun == "" || *wsRun == "" || *httpRun == "" || *refreshRun == "" {
		return errors.New("shape: 要给 -version、-hello、-ws、-http、-refresh")
	}
	runs := map[string][]observation{}
	for name, path := range map[string]string{"hello": *helloRun, "ws": *wsRun, "http": *httpRun, "refresh": *refreshRun} {
		obs, err := readObservations(path)
		if err != nil {
			return err
		}
		runs[name] = obs
	}
	s, err := buildShape(runs, *version)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(s.Format())
	return err
}

func readObservations(path string) ([]observation, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []observation
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var o observation
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, o)
	}
	return out, sc.Err()
}

func buildShape(runs map[string][]observation, version string) (clientshape.Shape, error) {
	s := clientshape.Shape{TLS: map[string]clientshape.Hello{}, Requests: map[string]clientshape.Request{}}

	h := find(runs["hello"], func(o observation) bool { return o.Hello != "" && o.Host == "chatgpt.com" })
	if h == nil {
		return s, errors.New("hello 那轮没抓到 chatgpt.com 的握手")
	}
	var err error
	if s.TLS["http"], err = normalizeHello(h.Hello, false); err != nil {
		return s, err
	}

	ws := find(runs["ws"], func(o observation) bool {
		return o.Method == "GET" && o.Host == "chatgpt.com" && path(o) == responsesPath && strings.EqualFold(header(o, "Upgrade"), "websocket")
	})
	if ws == nil {
		return s, errors.New("ws 那轮没抓到 WebSocket 握手")
	}
	wh := find(runs["ws"], func(o observation) bool { return o.Hello != "" && o.Conn == ws.Conn })
	if wh == nil {
		return s, errors.New("ws 那轮没抓到 WebSocket 连接的 TLS 握手")
	}
	if s.TLS["ws"], err = normalizeHello(wh.Hello, true); err != nil {
		return s, err
	}

	want := []struct {
		key, run, desc string
		match          func(observation) bool
		obs            *observation
	}{
		{key: "responses_ws", desc: "WebSocket 握手", obs: ws},
		{key: "responses_fallback", run: "ws", desc: "连不上 WebSocket 后的 HTTP 生成请求", match: isPost("chatgpt.com", responsesPath)},
		{key: "models", run: "ws", desc: "模型目录请求", match: func(o observation) bool {
			return o.Method == "GET" && o.Host == "chatgpt.com" && path(o) == modelsPath
		}},
		{key: "responses", run: "http", desc: "关了 WebSocket 时的 HTTP 生成请求", match: isPost("chatgpt.com", responsesPath)},
		{key: "refresh", run: "refresh", desc: "令牌刷新请求", match: isPost("auth.openai.com", "/oauth/token")},
	}
	for _, w := range want {
		o := w.obs
		if o == nil {
			o = find(runs[w.run], w.match)
		}
		if o == nil {
			return s, fmt.Errorf("%s 那轮没抓到%s", w.run, w.desc)
		}
		r, err := request(*o, version)
		if err != nil {
			return s, fmt.Errorf("%s：%w", w.desc, err)
		}
		if w.key == "models" || w.key == "refresh" {
			for i, h := range r.Headers {
				if strings.EqualFold(h.Name, "user-agent") {
					r.Headers[i].Value = clientshape.WithoutGenSuffix(h.Value)
				}
			}
		}
		s.Requests[w.key] = r
	}
	return s, nil
}

func normalizeHello(hexMsg string, shuffled bool) (clientshape.Hello, error) {
	msg, err := hex.DecodeString(hexMsg)
	if err != nil {
		return clientshape.Hello{}, err
	}
	return clientshape.Normalize(msg, shuffled)
}

func find(obs []observation, match func(observation) bool) *observation {
	for i := range obs {
		if match(obs[i]) {
			return &obs[i]
		}
	}
	return nil
}

func isPost(host, p string) func(observation) bool {
	return func(o observation) bool { return o.Method == "POST" && o.Host == host && path(o) == p }
}

func path(o observation) string {
	p, _, _ := strings.Cut(o.Target, "?")
	return p
}

func header(o observation, name string) string {
	for _, kv := range o.Headers {
		if strings.EqualFold(kv[0], name) {
			return kv[1]
		}
	}
	return ""
}

// request 把一个请求归一：查询参数只记名字，请求头见 clientshape.Headers，请求体解压后记字段名和 zstd 帧头。
func request(o observation, version string) (clientshape.Request, error) {
	r := clientshape.Request{Method: o.Method, Host: o.Host, Path: path(o), Headers: clientshape.Headers(o.Headers, version)}
	if _, q, ok := strings.Cut(o.Target, "?"); ok {
		for _, kv := range strings.Split(q, "&") {
			k, _, _ := strings.Cut(kv, "=")
			if name, err := url.QueryUnescape(k); err == nil {
				r.Query = append(r.Query, name)
			}
		}
	}
	if len(o.Body) == 0 {
		return r, nil
	}
	body := o.Body
	switch enc := strings.ToLower(header(o, "Content-Encoding")); enc {
	case "":
	case "zstd":
		frame, err := clientshape.ZstdFrame(body)
		if err != nil {
			return r, err
		}
		r.Frame = frame
		d, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			return r, err
		}
		defer d.Close()
		if body, err = io.ReadAll(d); err != nil {
			return r, fmt.Errorf("解压请求体：%w", err)
		}
	default:
		return r, fmt.Errorf("没见过的请求体编码 %q", enc)
	}
	ctype := strings.ToLower(header(o, "Content-Type"))
	switch {
	case strings.Contains(ctype, "json"):
		fields, err := clientshape.BodyFields(body)
		if err != nil {
			return r, err
		}
		r.Body = fields
	case strings.Contains(ctype, "x-www-form-urlencoded"):
		for _, kv := range strings.Split(string(body), "&") {
			k, _, _ := strings.Cut(kv, "=")
			r.Body = append(r.Body, k)
		}
	}
	return r, nil
}
