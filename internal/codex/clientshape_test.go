package codex

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/shiceai/codex2api/internal/codex/clientshape"
)

// 基准（client-shape.json）是流水线离线实抓官方 CLI 得出的请求形态，代码里固定的握手字节、请求头顺序、UA 拼法、
// 请求体压缩帧头要和它一致：换了实抓的握手、改了头顺序时基准要一起换（形态摘要随之变化，核对表里旧形态的版本不再声明），
// 反过来也一样。
func TestClientShapeMatchesCode(t *testing.T) {
	base := mustShape(clientShapeRaw)

	// 握手：Linux 上 HTTP 的 OpenSSL、WebSocket 的 rustls（每条连接打乱扩展顺序，按类型排了比）。
	for key, c := range map[string]struct {
		raw      string
		shuffled bool
	}{"http": {helloHTTPOpenSSL, false}, "ws": {helloWSRustls, true}} {
		raw, err := hex.DecodeString(c.raw)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := clientshape.Records(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := clientshape.Normalize(msg, c.shuffled)
		if err != nil {
			t.Fatal(err)
		}
		want, ok := base.TLS[key]
		if !ok {
			t.Fatalf("基准里没有握手 %s", key)
		}
		gotJSON := clientshape.Shape{TLS: map[string]clientshape.Hello{key: got}}.Format()
		wantJSON := clientshape.Shape{TLS: map[string]clientshape.Hello{key: want}}.Format()
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("握手 %s 和基准不同：\n代码\n%s\n基准\n%s", key, gotJSON, wantJSON)
		}
	}
	if len(base.TLS) != 2 {
		t.Errorf("基准的握手应只有 http、ws：%d 个", len(base.TLS))
	}

	// 请求头顺序：基准里的头都在代码的顺序表里、相对顺序相同。代码的表是各种情形的并集（如 cookie、version 只在
	// 有的情形出现），基准是一次实抓。
	gen := append(slices.Clone(httpGenHeaderOrder), "host", "content-length")
	orders := map[string][]string{
		"models":             modelsHeaderOrder,
		"refresh":            refreshHeaderOrder,
		"responses":          gen,
		"responses_fallback": gen,
		"responses_ws":       append(slices.Clone(wsHeaderOrder), "sec-websocket-extensions"),
	}
	for key, r := range base.Requests {
		order, ok := orders[key]
		if !ok {
			t.Errorf("基准的请求 %s 没有对应的代码", key)
			continue
		}
		last := -1
		for _, h := range r.Headers {
			i := slices.Index(order, h.Name)
			if i < 0 {
				t.Errorf("%s：基准里的头 %s 不在代码的顺序表里", key, h.Name)
				continue
			}
			if i < last {
				t.Errorf("%s：头 %s 的位置和基准不同", key, h.Name)
			}
			last = i
		}
	}
	if len(base.Requests) != len(orders) {
		t.Errorf("基准有 %d 个请求，代码对应 %d 个", len(base.Requests), len(orders))
	}

	// 取值：代码自己写的头和基准一致。UA 按画像拼，三个系统的画像归一后都一样（系统段、终端换成标记）。
	v := builtinVersion
	for key, r := range base.Requests {
		for _, h := range r.Headers {
			var want []string
			switch strings.ToLower(h.Name) {
			case "originator":
				want = []string{clientOriginator}
			case "version":
				want = []string{clientshape.VersionMark}
			case "openai-beta":
				want = []string{wsBeta}
			case "sec-websocket-extensions":
				want = []string{wsExtensions}
			case "user-agent":
				for _, p := range clientProfiles {
					ua := clientshape.UserAgent(p.userAgent(v, key != "models" && key != "refresh"), v)
					want = append(want, ua)
				}
			default:
				continue
			}
			for _, w := range want {
				if h.Value != w {
					t.Errorf("%s：%s = %q，代码是 %q", key, h.Name, h.Value, w)
				}
			}
		}
	}

	// 生成请求体的 zstd 帧头。
	for _, key := range []string{"responses", "responses_fallback"} {
		if got, want := base.Requests[key].Frame, hex.EncodeToString(zstdFrameHeader); got != want {
			t.Errorf("%s：基准的帧头 %s，代码是 %s", key, got, want)
		}
	}
}
