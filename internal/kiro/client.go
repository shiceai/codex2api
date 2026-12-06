// Package kiro 是 Kiro 上游（AWS CodeWhisperer / Amazon Q）的客户端：凭据、请求头、控制面（额度、模型目录）、
// 数据面（Anthropic Messages 转 Kiro 请求、AWS event-stream 解码、Kiro 事件转回 Messages）和上游错误分类。
//
// 请求形态（端点、请求头、请求体字段）还没有对照官方客户端实抓核对过，注释里标"未实抓核对"的地方以后实抓时逐项核对。
// 目前只支持 Kiro API Key 凭据（ksk_ 开头），数据面走 Kiro CLI 的端点。
package kiro

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRegion 是 API Key 凭据默认的区域。用量、模型类接口只在 us-east-1、eu-central-1 提供。
	DefaultRegion = "us-east-1"
	// DefaultVersion 是 Kiro 版本号的内置值（未实抓核对）：数据面声明的 CLI 版本固定用它；
	// 控制面声明的 IDE 版本在取到官方最新版本前用它，见 FetchLatestVersion。
	DefaultVersion = "2.3.0"
	// usageAPIVersion 是 getUsageLimits 先用的旧版本号（未实抓核对），上游拒绝时换最新版本。
	usageAPIVersion = "0.9.2"
	// 请求头里声明的系统和 Node 版本（未实抓核对）。
	defaultOS          = "macos"
	defaultNodeVersion = "22.22.0"
)

// Credential 是一个 Kiro 账号的凭据。
type Credential struct {
	// APIKey 是 Kiro API Key（ksk_ 开头），直接放进 Authorization，不需要刷新。
	APIKey string
	// MachineID 是请求头里声明的设备标识（64 位十六进制），空时按 MachineID(APIKey) 算。
	MachineID string
	// Region 是账号所在区域，空为 DefaultRegion。
	Region string
}

func (c Credential) machineID() string {
	if c.MachineID != "" {
		return c.MachineID
	}
	return MachineID(c.APIKey)
}

func (c Credential) region() string {
	if c.Region != "" {
		return c.Region
	}
	return DefaultRegion
}

// MachineID 由 API Key 派生设备标识：sha256("KiroAPIKey/" + key) 的十六进制（未实抓核对）。
// Key 不会轮换，派生值稳定，同一个 Key 每次请求声明的设备相同。
func MachineID(apiKey string) string {
	sum := sha256.Sum256([]byte("KiroAPIKey/" + apiKey))
	return hex.EncodeToString(sum[:])
}

// MaskKey 只留 Key 的前 8 位和后 4 位，用于日志和界面。
func MaskKey(key string) string {
	if len(key) <= 12 {
		return strings.Repeat("*", len(key))
	}
	return key[:8] + "…" + key[len(key)-4:]
}

// Options 覆盖上游默认值，留空的字段用默认值。测试时把基址指向 httptest。
type Options struct {
	// RuntimeBase 是数据面基址，空时按区域：https://q.{region}.amazonaws.com。
	RuntimeBase string
	// ManagementBase 是控制面（额度、模型目录）基址，空时按区域，同上。
	ManagementBase string
	// Version 是控制面声明的 Kiro IDE 版本号的初值，空为 DefaultVersion；运行中用 SetVersion 换成官方最新版本。
	Version string
	// VersionURL 是官方发布元数据的地址，空为 VersionMetadataURL（见 FetchLatestVersion）。
	VersionURL string
}

// Client 是无状态的上游客户端，控制面和数据面共用，可并发使用。
type Client struct {
	direct         route    // 直连（或进程的 HTTPS_PROXY 环境变量）
	routes         sync.Map // 代理地址 → *route，见 proxy.go
	runtimeBase    string
	managementBase string
	versionURL     string
	version        atomic.Pointer[string]
}

// NewClient 构造一个上游客户端。
func NewClient(o Options) *Client {
	c := &Client{
		direct: route{
			control: &http.Client{Timeout: 30 * time.Second},
			data:    &http.Client{Transport: newDataTransport(http.ProxyFromEnvironment)},
		},
		runtimeBase:    strings.TrimRight(o.RuntimeBase, "/"),
		managementBase: strings.TrimRight(o.ManagementBase, "/"),
		versionURL:     o.VersionURL,
	}
	c.SetVersion(o.Version)
	return c
}

// SetVersion 换掉控制面请求头里声明的 Kiro IDE 版本号，空串恢复成 DefaultVersion。数据面的 CLI 版本不受影响。
func (c *Client) SetVersion(v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = DefaultVersion
	}
	c.version.Store(&v)
}

// Version 返回控制面当前声明的 Kiro IDE 版本号。
func (c *Client) Version() string { return *c.version.Load() }

func (c *Client) runtimeURL(region string) string {
	if c.runtimeBase != "" {
		return c.runtimeBase
	}
	return "https://q." + region + ".amazonaws.com"
}

func (c *Client) managementURL(region string) string {
	if c.managementBase != "" {
		return c.managementBase
	}
	return "https://q." + region + ".amazonaws.com"
}

// 数据面（Kiro CLI 端点）的 UA（未实抓核对）：声明的是 CLI 的版本，固定用内置的默认值，
// 不跟着官方 IDE 的版本号变（取到的 IDE 版本只用在控制面）。
const (
	cliVersion = DefaultVersion
	cliSDK     = "aws-sdk-rust/1.3.15 ua/2.1 api/codewhispererstreaming/0.1.14474"
	cliTarget  = "AmazonCodeWhispererStreamingService.GenerateAssistantResponse"
)

// setDataHeaders 设置数据面请求头：Kiro CLI 端点，AWS JSON 1.0 协议，按 x-amz-target 区分操作。
func (c *Client) setDataHeaders(h http.Header, cred Credential) {
	h.Set("Content-Type", "application/x-amz-json-1.0")
	h.Set("X-Amz-Target", cliTarget)
	h.Set("X-Amzn-Codewhisperer-Optout", "false")
	h.Set("X-Amz-User-Agent", fmt.Sprintf("%s os/%s lang/rust/1.92.0 m/F app/AmazonQ-For-CLI", cliSDK, defaultOS))
	h.Set("User-Agent", fmt.Sprintf("%s os/%s lang/rust/1.92.0 md/appVersion-%s app/AmazonQ-For-CLI", cliSDK, defaultOS, cliVersion))
	setCommonHeaders(h, cred, 3)
}

// setManagementHeaders 设置控制面（getUsageLimits、ListAvailableModels）请求头：IDE 风格的 UA（未实抓核对）。
func setManagementHeaders(h http.Header, cred Credential, version string) {
	id := cred.machineID()
	h.Set("X-Amz-User-Agent", fmt.Sprintf("aws-sdk-js/1.0.0 KiroIDE-%s-%s", version, id))
	h.Set("User-Agent", fmt.Sprintf("aws-sdk-js/1.0.0 ua/2.1 os/%s lang/js md/nodejs#%s api/codewhispererruntime#1.0.0 m/N,E KiroIDE-%s-%s",
		defaultOS, defaultNodeVersion, version, id))
	setCommonHeaders(h, cred, 1)
}

func setCommonHeaders(h http.Header, cred Credential, maxAttempts int) {
	h.Set("Amz-Sdk-Invocation-Id", newUUID())
	h.Set("Amz-Sdk-Request", fmt.Sprintf("attempt=1; max=%d", maxAttempts))
	h.Set("Authorization", "Bearer "+cred.APIKey)
	h.Set("Tokentype", "API_KEY")
}

// newUUID 生成随机的 UUID v4。
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand 不会失败
	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	b[6] = b[6]&0x0f | 0x40 // 版本 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 变体
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// derivedUUID 由种子稳定派生一个 UUID v4 格式的字符串，同一种子每次相同。
func derivedUUID(kind, seed string) string {
	sum := sha256.Sum256([]byte("codex2api:" + kind + "\x00" + seed))
	var b [16]byte
	copy(b[:], sum[:16])
	return formatUUID(b)
}
