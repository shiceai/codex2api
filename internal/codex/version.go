package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 客户端版本跟随：通用层每小时调一次 CheckVersion（运维页"官方版本检查"），查 npm 上 @openai/codex 的 latest，
// 是完整的正式发布、又比现在声明的新时换用；生成、模型目录（client_version）、令牌刷新等请求的版本和 UA 都跟着变。
// 查不到时保留现在的，只升不降，最低是内置的 baseClientVersion。查到的版本由通用层落库，启动时经 UseVersion 恢复。

const (
	npmLatestURL = "https://registry.npmjs.org/@openai%2Fcodex/latest"
	npmPackage   = "@openai/codex"
	// npmBodyLimit 是 latest 文档读取的上限，npmTimeout 是一次查询最多多久。
	npmBodyLimit = 256 << 10
	npmTimeout   = 30 * time.Second
	// versionPartMax 是版本号每一段的上限，防止异常的大版本号把声明的版本顶上去后再也降不回来。
	versionPartMax = 999
)

// npmPlatforms 是正式发布必须带齐的平台包：optionalDependencies 里 @openai/codex-<平台> 是
// npm:@openai/codex@<版本>-<平台>。缺了或对不上说明不是同一次完整的官方发布，不跟。
var npmPlatforms = []string{"darwin-arm64", "darwin-x64", "linux-arm64", "linux-x64", "win32-arm64", "win32-x64"}

// npmClient 查 npm：不跟随跳转（只认官方地址的直接回答），走环境变量里的全局代理。
var npmClient = &http.Client{
	Timeout:       npmTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ClientVersion 是现在对上游声明的客户端版本。
func (a *Adapter) ClientVersion() string {
	if v := a.version.Load(); v != nil {
		return *v
	}
	return baseClientVersion
}

// userAgent 是非生成请求（models、令牌、额度）的客户端 UA：按画像拼，不带生成请求的应用后缀。
func (a *Adapter) userAgent() string {
	return a.profile().userAgent(a.ClientVersion(), false)
}

// userAgentGen 是生成请求和 WebSocket 握手的 UA：末尾多 "(<originator>; <版本>)"（实抓）。
func (a *Adapter) userAgentGen() string {
	return a.profile().userAgent(a.ClientVersion(), true)
}

// CheckVersion 查一次 npm 上的正式版，比现在声明的新就换用。
func (a *Adapter) CheckVersion(ctx context.Context) (string, error) {
	latest, err := a.fetchLatestVersion(ctx)
	if err != nil {
		return "", err
	}
	cur, changed := a.useVersion(latest)
	if changed {
		slog.InfoContext(ctx, "跟进官方 Codex CLI 版本", "version", cur)
	}
	return "官方最新 " + latest + "，请求声明 " + cur, nil
}

// UseVersion 换用上次查到的版本（启动时从库里恢复）：比现在声明的旧或认不出时不换。
func (a *Adapter) UseVersion(v string) {
	a.useVersion(v)
}

// useVersion 在 v 比现在声明的新时换用，返回换后声明的版本和是否换了。
func (a *Adapter) useVersion(v string) (string, bool) {
	for {
		old := a.version.Load()
		cur := baseClientVersion
		if old != nil {
			cur = *old
		}
		if !versionNewer(v, cur) {
			return cur, false
		}
		if a.version.CompareAndSwap(old, &v) {
			return v, true
		}
	}
}

// fetchLatestVersion 取 npm 上 @openai/codex 的 latest，校验后返回版本号。
func (a *Adapter) fetchLatestVersion(ctx context.Context) (string, error) {
	u := npmLatestURL
	if a.registry != "" {
		u = a.registry
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := npmClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("codex: npm: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("codex: npm: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, npmBodyLimit+1))
	if err != nil {
		return "", fmt.Errorf("codex: npm: %w", err)
	}
	if len(raw) > npmBodyLimit {
		return "", fmt.Errorf("codex: npm: response over %d bytes", npmBodyLimit)
	}
	return parseNPMRelease(raw)
}

// parseNPMRelease 从 latest 文档取版本号：包名对、版本是不超过 versionPartMax 的正式版（没有预发布、构建后缀）、
// 各平台包指向同一个版本。
func parseNPMRelease(raw []byte) (string, error) {
	var doc struct {
		Name     string            `json:"name"`
		Version  string            `json:"version"`
		Optional map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("codex: npm: decode: %w", err)
	}
	if doc.Name != npmPackage {
		return "", fmt.Errorf("codex: npm: package %q", doc.Name)
	}
	if _, ok := parseVersion(doc.Version); !ok {
		return "", fmt.Errorf("codex: npm: version %q is not a plain release", doc.Version)
	}
	for _, p := range npmPlatforms {
		if doc.Optional[npmPackage+"-"+p] != "npm:"+npmPackage+"@"+doc.Version+"-"+p {
			return "", fmt.Errorf("codex: npm: platform package %s does not match %s", p, doc.Version)
		}
	}
	return doc.Version, nil
}

// parseVersion 解析"主.次.修订"的正式版本号，每段是不带前导零、不超过 versionPartMax 的十进制数。
func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 1 && p[0] == '0' || strings.TrimLeft(p, "0123456789") != "" {
			return out, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n > versionPartMax {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// versionNewer 判断 a 是否比 b 新；认不出的版本号不算新。
func versionNewer(a, b string) bool {
	va, ok := parseVersion(a)
	if !ok {
		return false
	}
	vb, ok := parseVersion(b)
	if !ok {
		return true
	}
	for i := range va {
		if va[i] != vb[i] {
			return va[i] > vb[i]
		}
	}
	return false
}
