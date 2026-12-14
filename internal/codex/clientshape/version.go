package clientshape

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Package 是官方 CLI 在 npm 上的包名。
const Package = "@openai/codex"

// ReleasePlatforms 是正式发布必须带齐的平台包：optionalDependencies 里 @openai/codex-<平台> 是
// npm:@openai/codex@<版本>-<平台>。缺了或对不上说明不是同一次完整的官方发布。
var ReleasePlatforms = []string{"darwin-arm64", "darwin-x64", "linux-arm64", "linux-x64", "win32-arm64", "win32-x64"}

// ParseRelease 从 npm 的版本文档（latest 或指定版本）取版本号：包名对、版本是正式版（见 ParseVersion）、各平台包指向
// 同一个版本。
func ParseRelease(raw []byte) (string, error) {
	var doc struct {
		Name     string            `json:"name"`
		Version  string            `json:"version"`
		Optional map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("clientshape: release: decode: %w", err)
	}
	if doc.Name != Package {
		return "", fmt.Errorf("clientshape: release: package %q", doc.Name)
	}
	if _, ok := ParseVersion(doc.Version); !ok {
		return "", fmt.Errorf("clientshape: release: version %q is not a plain release", doc.Version)
	}
	for _, p := range ReleasePlatforms {
		if doc.Optional[Package+"-"+p] != "npm:"+Package+"@"+doc.Version+"-"+p {
			return "", fmt.Errorf("clientshape: release: platform package %s does not match %s", p, doc.Version)
		}
	}
	return doc.Version, nil
}

// versionPartMax 是版本号每一段的上限，防止异常的大版本号把声明的版本顶上去后再也降不回来。
const versionPartMax = 999

// ParseVersion 解析"主.次.修订"的正式版本号，每段是不带前导零、不超过 999 的十进制数。
func ParseVersion(v string) ([3]int, bool) {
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

// Newer 判断 a 是否比 b 新；认不出的 a 不算新，认不出的 b 比谁都旧。
func Newer(a, b string) bool {
	va, ok := ParseVersion(a)
	if !ok {
		return false
	}
	vb, ok := ParseVersion(b)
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
