package kiro

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// VersionMetadataURL 是官方稳定版的发布元数据，currentRelease 是当前 Kiro 版本号（未实抓核对）。
// 各平台的版本号相同；win32 的路径在 CDN 上返回 403，所以用 linux-x64 的。
const VersionMetadataURL = "https://prod.download.desktop.kiro.dev/stable/metadata-linux-x64-stable.json"

// FetchLatestVersion 读官方最新的 Kiro 版本号，url 为空时用 Options.VersionURL，再空用 VersionMetadataURL。
// 直连，不经账号代理。
func (c *Client) FetchLatestVersion(ctx context.Context, url string) (string, error) {
	if url == "" {
		url = c.versionURL
	}
	if url == "" {
		url = VersionMetadataURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.direct.control.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("kiro: version metadata: HTTP %d", resp.StatusCode)
	}
	var meta struct {
		CurrentRelease string `json:"currentRelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return "", fmt.Errorf("kiro: version metadata: %w", err)
	}
	v := strings.TrimSpace(meta.CurrentRelease)
	if v == "" {
		return "", fmt.Errorf("kiro: version metadata has no currentRelease")
	}
	return v, nil
}
