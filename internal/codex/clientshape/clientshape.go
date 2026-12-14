// Package clientshape 描述官方 Codex CLI 的请求形态：TLS 握手、请求头（顺序、写法、不随请求变化的取值）、User-Agent
// 的格式、请求体的字段。随连接、账号和请求变化的部分（随机数、密钥、令牌、各种 ID、长度）去掉，同一版本的 CLI 每次
// 抓到的结果相同。
//
// 用在两处：scripts/clientcheck 离线实抓官方 CLI 得出一份，和仓库里的基准（codex/client-shape.json，和代码里固定的
// 握手字节、请求头顺序由测试绑在一起）比，一致时把这个版本记进核对表（codex/client-versions.json）；codex 适配用基准的
// 摘要（ID）从核对表里认出和自己请求形态一致的版本。
package clientshape

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Shape 是一个版本的请求形态。
type Shape struct {
	// TLS 是握手："http" 是 Linux 上 HTTP 请求的（vendored OpenSSL），"ws" 是 WebSocket 的（rustls，各系统相同）。
	TLS map[string]Hello `json:"tls"`
	// Requests 是各请求的形态，键见 scripts/clientcheck（如 "models"、"responses"）。
	Requests map[string]Request `json:"requests"`
}

// Request 是一个请求的形态。
type Request struct {
	Method string `json:"method"`
	Host   string `json:"host"`
	Path   string `json:"path"`
	// Query 是查询参数名，按出现顺序。
	Query []string `json:"query,omitempty"`
	// Headers 是请求头，按发出的顺序和写法。
	Headers []Header `json:"headers"`
	// Body 是 JSON 请求体的字段名，按出现顺序；值是对象时，它的字段跟在后面写成"外层.内层"。
	Body []string `json:"body,omitempty"`
	// Frame 是请求体的 zstd 帧头（十六进制），原始长度这一段写成 "<fcs>"；请求体没压缩时为空。
	Frame string `json:"frame,omitempty"`
}

// Header 是一个请求头。Value 是 Varies 时取值随请求变化，不比。
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Varies 是取值随请求变化的请求头的 Value。
const Varies = "*"

// VersionMark、OSMark、ArchMark、TerminalMark 是归一后取值里客户端版本、User-Agent 的系统段和终端段的写法。
const (
	VersionMark  = "{version}"
	OSMark       = "{os}"
	ArchMark     = "{arch}"
	TerminalMark = "{terminal}"
)

// varying 是取值随账号、对话、请求或模型变化的请求头（名字小写）：只记名字。
var varying = map[string]bool{
	"authorization": true, "chatgpt-account-id": true, "cookie": true, "content-length": true,
	"session-id": true, "thread-id": true, "x-client-request-id": true, "x-codex-window-id": true,
	"x-codex-turn-metadata": true, "x-codex-installation-id": true, "x-codex-routing-hint": true,
	"sec-websocket-key": true,
}

// uaRe 认 CLI 的 User-Agent："<客户端>/<版本> (<系统> <系统版本>; <架构>) <终端><后缀>"。
var uaRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/(\S+) \(([^;()]*); ([^()]*)\) (\S+)(.*)$`)

// UserAgent 把 User-Agent 归一：系统段、架构、终端换成标记，版本号换成 VersionMark。认不出格式时只换版本号。
func UserAgent(ua, version string) string {
	if m := uaRe.FindStringSubmatch(ua); m != nil {
		ua = m[1] + "/" + m[2] + " (" + OSMark + "; " + ArchMark + ") " + TerminalMark + m[6]
	}
	return markVersion(ua, version)
}

func markVersion(s, version string) string {
	if version == "" {
		return s
	}
	return strings.ReplaceAll(s, version, VersionMark)
}

// Headers 把发出的请求头（名字、取值，按顺序）归一：名字照原样，随请求变化的取值记成 Varies，User-Agent 见 UserAgent，
// 其余取值里的版本号换成 VersionMark。
func Headers(raw [][2]string, version string) []Header {
	out := make([]Header, 0, len(raw))
	for _, kv := range raw {
		name, value := kv[0], kv[1]
		switch lc := strings.ToLower(name); {
		case varying[lc]:
			value = Varies
		case lc == "user-agent":
			value = UserAgent(value, version)
		default:
			value = markVersion(value, version)
		}
		out = append(out, Header{Name: name, Value: value})
	}
	return out
}

// genSuffixRe 认生成请求 User-Agent 末尾的 "(<客户端>; <版本>)"（版本已换成标记）。
var genSuffixRe = regexp.MustCompile(` \([A-Za-z0-9_.-]+; ` + regexp.QuoteMeta(VersionMark) + `\)$`)

// WithoutGenSuffix 去掉归一后 User-Agent 末尾的 "(<客户端>; {version})"。CLI 进程里有的 HTTP 客户端建在加这段之前，
// 模型目录、令牌刷新这类请求带不带它不固定（实抓 0.177.1 两种都有），比之前先去掉。
func WithoutGenSuffix(ua string) string { return genSuffixRe.ReplaceAllString(ua, "") }

// BodyFields 列出 JSON 对象的字段名，按出现顺序；值是对象时，它的字段按名字排、跟在后面写成"外层.内层"（只展开一层；
// 里层可能是无序表，如生成请求的 client_metadata 每次顺序不同）。
func BodyFields(b []byte) ([]string, error) {
	keys, values, err := objectKeys(b)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, k := range keys {
		out = append(out, k)
		if v := bytes.TrimSpace(values[i]); len(v) > 0 && v[0] == '{' {
			sub, _, err := objectKeys(v)
			if err != nil {
				return nil, err
			}
			slices.Sort(sub)
			for _, s := range sub {
				out = append(out, k+"."+s)
			}
		}
	}
	return out, nil
}

// objectKeys 按出现顺序取 JSON 对象的字段名和各自的原始值。
func objectKeys(b []byte) ([]string, []json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, fmt.Errorf("clientshape: not a JSON object")
	}
	var keys []string
	var values []json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		k, ok := t.(string)
		if !ok {
			return nil, nil, fmt.Errorf("clientshape: bad JSON object key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		keys = append(keys, k)
		values = append(values, v)
	}
	return keys, values, nil
}

// ZstdFrame 写出 zstd 帧头（十六进制）：魔数、帧头描述、窗口、字典 ID 照原样，原始长度（随请求体变化）写成 "<fcs>"。
// 不是 zstd 帧时返回 error。
func ZstdFrame(b []byte) (string, error) {
	if len(b) < 5 || !bytes.Equal(b[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		return "", fmt.Errorf("clientshape: not a zstd frame")
	}
	fhd := b[4]
	single := fhd&0x20 != 0
	n := 5
	if !single {
		n++
	}
	n += []int{0, 1, 2, 4}[fhd&0x03]
	fcs := []int{0, 2, 4, 8}[fhd>>6]
	if single && fhd>>6 == 0 {
		fcs = 1
	}
	if len(b) < n+fcs {
		return "", fmt.Errorf("clientshape: truncated zstd frame header")
	}
	out := hex.EncodeToString(b[:n])
	if fcs > 0 {
		out += "<fcs>"
	}
	return out, nil
}

// Parse 读一份形态（JSON），不认识的字段报错。
func Parse(raw []byte) (Shape, error) {
	var s Shape
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Shape{}, fmt.Errorf("clientshape: %w", err)
	}
	if len(s.TLS) == 0 || len(s.Requests) == 0 {
		return Shape{}, fmt.Errorf("clientshape: empty shape")
	}
	return s, nil
}

// Format 写出形态的规范 JSON（缩进两格、以换行结尾）：仓库里的基准和流水线的产出都是它，逐行比对就能看出差在哪。
func (s Shape) Format() []byte {
	b, _ := json.MarshalIndent(s, "", "  ")
	return append(b, '\n')
}

// ID 是形态的摘要：紧凑 JSON 的 SHA-256 的前 12 位十六进制。和写法（缩进、换行）无关。
func (s Shape) ID() string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// Equal 报告两份形态是否相同。
func (s Shape) Equal(o Shape) bool { return bytes.Equal(s.Format(), o.Format()) }
