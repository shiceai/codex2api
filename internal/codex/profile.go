package codex

// 客户端画像：对上游呈现的官方 Codex 客户端身份。要骗过上游的指纹核对，TLS 握手（JA3、JA4）、User-Agent 和 Originator
// 必须同一个真实客户端一致，所以画像把三者绑在一起：HTTP 走各系统的系统 TLS 栈（Windows SChannel、Linux OpenSSL、
// macOS SecureTransport），WebSocket 走 rustls（和系统无关，三系统逐字节相同）；UA 的系统段跟着选的系统写，originator
// 跟着选的客户端写（CLI、VS Code、Desktop）。
//
// 指纹数据是官方 Codex CLI 0.177.1 的实抓原始 ClientHello（2026-12-11，见内部文档的实抓记录；直连抓包，非 MITM——设
// CODEX_CA_CERTIFICATE 走 MITM 时客户端会改用 rustls，那不是直连形态）。通用层不认画像，只认 *outbound.Fingerprint
// （抓到的字节，用 uTLS 还原握手）和 upstream.ClientProfile（ID、显示名、是否已实抓）；画像的选择（全局默认、按账号覆盖）
// 经执行层随出口一起生效。

import (
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 客户端身份（originator）。实抓都是非交互的 codex exec：CLI 直接是 codex_exec；VS Code、Desktop 是各自的应用壳 spawn
// codex exec，用 CODEX_INTERNAL_ORIGINATOR_OVERRIDE 把前导 originator 改成应用名，生成请求 UA 的后缀仍是底座的
// codex_exec（实抓）。
const (
	originatorCLI     = "codex_exec"    // CLI：非交互 codex exec（实抓：三系统）
	originatorVSCode  = "codex_vscode"  // VS Code 扩展（实抓：Windows；其余系统按同规律推导）
	originatorDesktop = "codex_desktop" // Codex Desktop（未实抓，照 VS Code 的应用壳规律推导）
	// baseOriginator 是生成请求和 WebSocket 握手 UA 末尾 "(<originator>; <版本>)" 里的 originator：固定 codex_exec
	// （底座命令，实抓里 CLI、VS Code 都是它），不随前导 originator 变。
	baseOriginator = "codex_exec"
)

// 各路径的 TLS 指纹：按系统共用。HTTP 指纹按系统 TLS 后端分（同系统的 CLI、Desktop、VS Code 共用一个），WebSocket 的
// rustls 指纹三系统共用。ID 用作连接池缓存键的一部分，同指纹的连接才复用。
var (
	fpHTTPOpenSSL         = mustFingerprint("codex-http-openssl", helloHTTPOpenSSL)                 // Linux：OpenSSL，TLS 1.3，t13d301100
	fpHTTPSChannel        = mustFingerprint("codex-http-schannel", helloHTTPSChannel)               // Windows：SChannel，TLS 1.2，t12d180700
	fpHTTPSecureTransport = mustFingerprint("codex-http-securetransport", helloHTTPSecureTransport) // macOS：SecureTransport，TLS 1.2，t12d220700
	fpWSRustls            = mustFingerprint("codex-ws-rustls", helloWSRustls)                       // 所有系统：rustls，TLS 1.3，t13d101000
)

// clientProfile 是一份画像：客户端身份（originator、UA 的系统段）加 TLS 指纹（HTTP 按系统、WebSocket 共用 rustls）。
// 版本号不在画像里，跟着 npm 上的正式版走（见 version.go），UA 现拼。captured 记这份画像是否已实抓核对，没抓的在管理端标注。
type clientProfile struct {
	id         string                // 稳定标识：设置里的值、连接池缓存键的一部分，形如 "linux-cli"
	label      string                // 管理端显示名
	originator string                // Originator 头和 UA 前导的客户端名
	osType     string                // UA 系统段的系统名（os_info 的 os_type），如 "Mac OS"、"Windows"、"Debian"
	osVersion  string                // UA 系统段的系统版本
	arch       string                // UA 系统段的架构
	terminal   string                // UA 末尾的终端段
	httpFP     *outbound.Fingerprint // HTTP 路径的系统 TLS 指纹
	wsFP       *outbound.Fingerprint // WebSocket 路径的 rustls 指纹
	captured   bool                  // 是否已实抓核对
}

// clientProfiles 是可选画像的全集：系统 × 客户端身份。同系统的 TLS 指纹一致（直连都走系统 TLS，WS 都走 rustls），不同
// 身份只差 originator 和 UA 前导。顺序：CLI 三系统、VS Code 三系统、Desktop 三系统，第一个（linux-cli）是内置默认。
//
// 系统段（os_type / 版本 / 架构）都是实抓；终端段统一用 xterm-256color（实抓里 Windows 的 CLI、VS Code 都是它，各系统
// 原生终端未逐一实抓核对）。captured：CLI 三系统都实抓；VS Code 只 Windows 实抓（其余按同规律推导）；Desktop 未实抓。
var clientProfiles = buildProfiles()

func buildProfiles() []*clientProfile {
	oses := []struct {
		key, label, osType, osVersion, arch, terminal string
		httpFP                                        *outbound.Fingerprint
	}{
		{"linux", "Linux", "Debian", "12.0.0", "x86_64", "xterm-256color", fpHTTPOpenSSL},
		{"windows", "Windows", "Windows", "10.0.22631", "x86_64", "xterm-256color", fpHTTPSChannel},
		{"macos", "macOS", "Mac OS", "15.7.2", "arm64", "xterm-256color", fpHTTPSecureTransport},
	}
	ids := []struct {
		key, label, originator string
		capturedOn             map[string]bool // 该身份在哪些系统已实抓
	}{
		{"cli", "CLI", originatorCLI, map[string]bool{"linux": true, "windows": true, "macos": true}},
		{"vscode", "VS Code", originatorVSCode, map[string]bool{"windows": true}},
		{"desktop", "Desktop", originatorDesktop, map[string]bool{}},
	}
	out := make([]*clientProfile, 0, len(ids)*len(oses))
	for _, id := range ids {
		for _, os := range oses {
			out = append(out, &clientProfile{
				id: os.key + "-" + id.key, label: os.label + " · " + id.label,
				originator: id.originator, osType: os.osType, osVersion: os.osVersion, arch: os.arch,
				terminal: os.terminal, httpFP: os.httpFP, wsFP: fpWSRustls, captured: id.capturedOn[os.key],
			})
		}
	}
	return out
}

// defaultProfileID 是内置的全局默认画像：Linux CLI，和部署主机的实际系统一致（握手是 Linux OpenSSL、UA 是 Debian）。
// 全局默认可在设置里改（见 Adapter.defProfile），改了用那个。
const defaultProfileID = "linux-cli"

var profilesByID = func() map[string]*clientProfile {
	m := make(map[string]*clientProfile, len(clientProfiles))
	for _, p := range clientProfiles {
		m[p.id] = p
	}
	return m
}()

// defaultProfile 返回内置默认画像（不含设置里改过的全局默认，那个走 globalDefaultProfile）。
func defaultProfile() *clientProfile { return profilesByID[defaultProfileID] }

// globalDefaultProfile 返回当前全局默认画像：设置过的用设置的，否则用内置的 defaultProfileID。
func (a *Adapter) globalDefaultProfile() *clientProfile {
	if p := a.defProfile.Load(); p != nil {
		return p
	}
	return profilesByID[defaultProfileID]
}

// profileFor 返回账号这次出网该用的画像：账号单独覆盖了就用覆盖的（认不出的忽略），否则用全局默认。
func (a *Adapter) profileFor(acc upstream.Account) *clientProfile {
	if id := accountProfileID(acc.Settings); id != "" {
		if p := profilesByID[id]; p != nil {
			return p
		}
	}
	return a.globalDefaultProfile()
}

// Fingerprints 给出账号这次出网的 TLS 指纹（实现 upstream.Fingerprinter）：http 用于 HTTP 请求、ws 用于 WebSocket 握手。
func (a *Adapter) Fingerprints(acc upstream.Account) (http, ws *outbound.Fingerprint) {
	p := a.profileFor(acc)
	return p.httpFP, p.wsFP
}

var _ upstream.ClientProfiler = (*Adapter)(nil)

// ClientProfiles 列出全部可选画像（实现 upstream.ClientProfiler）。
func (a *Adapter) ClientProfiles() []upstream.ClientProfile {
	out := make([]upstream.ClientProfile, len(clientProfiles))
	for i, p := range clientProfiles {
		out[i] = upstream.ClientProfile{ID: p.id, Label: p.label, Captured: p.captured}
	}
	return out
}

// DefaultProfile 返回当前全局默认画像的 ID。
func (a *Adapter) DefaultProfile() string { return a.globalDefaultProfile().id }

// SetDefaultProfile 改全局默认画像（启动时从设置恢复、管理端可改），未知 ID 返回 error。
func (a *Adapter) SetDefaultProfile(id string) error {
	p := profilesByID[id]
	if p == nil {
		return fmt.Errorf("codex: 未知客户端画像 %q", id)
	}
	a.defProfile.Store(p)
	return nil
}

// AccountProfile 从账号的上游私有设置读出画像 ID（空串表示跟随全局默认）。
func (a *Adapter) AccountProfile(settings string) string { return accountProfileID(settings) }

// SetAccountProfile 把画像写进账号的上游私有设置并返回新的设置串：id 为空表示清除（跟随全局默认），未知 ID 返回 error。
func (a *Adapter) SetAccountProfile(settings, id string) (string, error) {
	if id != "" && profilesByID[id] == nil {
		return "", fmt.Errorf("codex: 未知客户端画像 %q", id)
	}
	s := parseAccountSettings(settings)
	s.Profile = id
	return s.encode()
}

// accountSettings 是账号上游私有设置的格式（JSON）。现在只有画像选择，以后要加别的上游私有设置往这里加字段。
type accountSettings struct {
	Profile string `json:"profile,omitempty"`
}

func parseAccountSettings(raw string) accountSettings {
	var s accountSettings
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &s)
	}
	return s
}

func (s accountSettings) encode() (string, error) {
	if s == (accountSettings{}) {
		return "", nil
	}
	b, err := json.Marshal(s)
	return string(b), err
}

func accountProfileID(raw string) string { return parseAccountSettings(raw).Profile }

// userAgent 拼 UA："<originator>/<版本> (<系统> <系统版本>; <架构>) <终端>"。生成请求和 WebSocket 握手末尾多
// "(codex_exec; <版本>)"（实抓的应用后缀，底座是 codex exec）；models、令牌、额度等请求没有这个后缀。
func (p *clientProfile) userAgent(version string, generation bool) string {
	ua := p.originator + "/" + version + " (" + p.osType + " " + p.osVersion + "; " + p.arch + ") " + p.terminal
	if generation {
		ua += " (" + baseOriginator + "; " + version + ")"
	}
	return ua
}

// mustFingerprint 把嵌入的实抓 ClientHello（十六进制，含 5 字节 TLS 记录头）解成指纹；数据是编译期常量，坏了就 panic。
func mustFingerprint(id, raw string) *outbound.Fingerprint {
	b, err := hex.DecodeString(raw)
	if err != nil {
		panic("codex: 内置 ClientHello " + id + " 无法解码：" + err.Error())
	}
	return &outbound.Fingerprint{ID: id, Raw: b}
}
