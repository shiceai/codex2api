package codex

// 客户端画像：对上游呈现的官方 Codex 客户端身份。要骗过上游的指纹核对，TLS 握手（JA3、JA4）和 User-Agent 必须同系统
// 一致，所以画像把两者绑在一起：HTTP 走各系统的系统 TLS 栈（Windows SChannel、Linux OpenSSL、macOS SecureTransport），
// WebSocket 走 rustls（和系统无关，三系统逐字节相同）；UA 的系统段跟着选的系统写。
//
// 指纹数据是官方 Codex CLI 0.177.1 的实抓原始 ClientHello（2026-12-11，见内部文档的实抓记录）。通用层不认画像，只认
// *outbound.Fingerprint（抓到的字节），用 uTLS 还原握手；画像的选择（全局默认、按账号覆盖）和经出口的实际出网接在
// 后续提交里，这里只定义画像和它的指纹、UA。

import (
	"encoding/hex"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 各路径的 TLS 指纹：按系统共用。HTTP 指纹按 TLS 后端分（同系统的 CLI、Desktop、VS Code 共用一个），WebSocket 的
// rustls 指纹三系统共用。ID 用作连接池缓存键的一部分，同指纹的连接才复用。
var (
	fpHTTPOpenSSL         = mustFingerprint("codex-http-openssl", helloHTTPOpenSSL)                 // Linux：OpenSSL，TLS 1.3，t13d301100
	fpHTTPSChannel        = mustFingerprint("codex-http-schannel", helloHTTPSChannel)               // Windows：SChannel，TLS 1.2，t12d180700
	fpHTTPSecureTransport = mustFingerprint("codex-http-securetransport", helloHTTPSecureTransport) // macOS：SecureTransport，TLS 1.2，t12d220700
	fpWSRustls            = mustFingerprint("codex-ws-rustls", helloWSRustls)                       // 所有系统：rustls，TLS 1.3，t13d101000
)

// clientProfile 是一份画像：客户端身份（originator、UA 的系统段）加 TLS 指纹（HTTP 按系统、WebSocket 共用 rustls）。
// 版本号不在画像里，跟着 npm 上的正式版走（见 version.go），UA 现拼。
type clientProfile struct {
	id         string                // 稳定标识：设置里的值、连接池缓存键的一部分
	label      string                // 管理端显示名
	originator string                // Originator 头和 UA 的客户端名
	osType     string                // UA 系统段的系统名（os_info 的 os_type），如 "Mac OS"、"Windows"、"Debian"
	osVersion  string                // UA 系统段的系统版本
	arch       string                // UA 系统段的架构
	terminal   string                // UA 末尾的终端段
	httpFP     *outbound.Fingerprint // HTTP 路径的系统 TLS 指纹
	wsFP       *outbound.Fingerprint // WebSocket 路径的 rustls 指纹
}

// clientProfiles 是可选画像，第一个是默认。现在只有三系统的 CLI（都已实抓）；Desktop、VS Code 只是 originator 和 UA
// 末尾的应用段不同（TLS 同系统一致），等拿到官方发布元数据里的应用版本号再补。
//
// 终端段统一用 xterm-256color（交互式会话常见值，和 codex_cli_rs 的交互身份相配）；实抓里 Linux 容器是 unknown、
// Windows Git Bash 是 xterm-256color，各系统原生终端未逐一实抓核对。
var clientProfiles = []*clientProfile{
	{id: "macos-cli", label: "macOS · CLI", originator: clientOriginator, osType: "Mac OS", osVersion: "15.7.2", arch: "arm64", terminal: "xterm-256color", httpFP: fpHTTPSecureTransport, wsFP: fpWSRustls},
	{id: "linux-cli", label: "Linux · CLI", originator: clientOriginator, osType: "Debian", osVersion: "12.0.0", arch: "x86_64", terminal: "xterm-256color", httpFP: fpHTTPOpenSSL, wsFP: fpWSRustls},
	{id: "windows-cli", label: "Windows · CLI", originator: clientOriginator, osType: "Windows", osVersion: "10.0.22631", arch: "x86_64", terminal: "xterm-256color", httpFP: fpHTTPSChannel, wsFP: fpWSRustls},
}

// defaultProfileID 是全局默认画像：macOS CLI（参考官方默认"看起来像 Mac"的取向；画像不改 TLS，部署在哪都一致）。
// 全局默认将来做成设置，补上 Desktop 画像后默认改成 macOS Desktop。
const defaultProfileID = "macos-cli"

var profilesByID = func() map[string]*clientProfile {
	m := make(map[string]*clientProfile, len(clientProfiles))
	for _, p := range clientProfiles {
		m[p.id] = p
	}
	return m
}()

// defaultProfile 返回全局默认画像。
func defaultProfile() *clientProfile { return profilesByID[defaultProfileID] }

// profile 返回这次出网该用的画像。现在固定用默认画像；全局默认设置和按账号覆盖接在后续提交里。
func (a *Adapter) profile() *clientProfile { return defaultProfile() }

// Fingerprints 给出账号这次出网的 TLS 指纹（实现 upstream.Fingerprinter）：http 用于 HTTP 请求、ws 用于 WebSocket
// 握手。现在按默认画像；按账号覆盖画像随设置一起接（存哪儿届时定），acc 先留着。
func (a *Adapter) Fingerprints(acc upstream.Account) (http, ws *outbound.Fingerprint) {
	p := a.profile()
	return p.httpFP, p.wsFP
}

// userAgent 拼 UA："<originator>/<版本> (<系统> <系统版本>; <架构>) <终端>"。生成请求和 WebSocket 握手末尾多
// "(<originator>; <版本>)"（实抓）；models、令牌、额度等请求没有这个后缀。
func (p *clientProfile) userAgent(version string, generation bool) string {
	ua := p.originator + "/" + version + " (" + p.osType + " " + p.osVersion + "; " + p.arch + ") " + p.terminal
	if generation {
		ua += " (" + p.originator + "; " + version + ")"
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
