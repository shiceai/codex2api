package codex

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 账号文件里给账号指定的出网代理（upstream.ProxySpecifier）。别的网关导出的账号文件有两种写法：
//   - 条目里的 outboundProxyUrl（或 outbound_proxy_url）：代理地址，空串表示直连；
//   - 条目里的 proxy_key 引用 proxies 列表里的一项（protocol、host、port、username、password）。列表可以在条目里
//     （管理端拆分文件时带上的），也可以和 accounts 同级。引用的代理要是启用的（status 为 active）、没有到期时间、
//     没有配回退策略，否则不导入，免得悄悄换了出口；socks5 改成 socks5h，域名交给代理解析。

var _ upstream.ProxySpecifier = (*Adapter)(nil)

// ImportProxy 返回凭据里给账号指定的代理地址（见上）。
func (a *Adapter) ImportProxy(raw string) (string, bool, error) {
	entry, doc := importEntry(raw)
	if entry == nil {
		return "", false, nil
	}
	for _, k := range []string{"outboundProxyUrl", "outbound_proxy_url"} {
		v, has := entry[k]
		if !has || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return "", false, fmt.Errorf("%w：%s 应是代理地址", upstream.ErrInvalidCredential, k)
		}
		return strings.TrimSpace(s), true, nil
	}
	key, has := entry["proxy_key"]
	if !has || key == nil {
		return "", false, nil
	}
	ks, _ := key.(string)
	if ks == "" {
		return "", false, fmt.Errorf("%w：proxy_key 应是非空的字符串", upstream.ErrInvalidCredential)
	}
	proxies, _ := entry["proxies"].([]any)
	if proxies == nil {
		proxies, _ = doc["proxies"].([]any)
	}
	var match map[string]any
	n := 0
	for _, p := range proxies {
		if m, _ := p.(map[string]any); m != nil && m["proxy_key"] == ks {
			match, n = m, n+1
		}
	}
	bad := func(format string, args ...any) (string, bool, error) {
		return "", false, fmt.Errorf("%w：账号引用的代理 %s "+format, append([]any{upstream.ErrInvalidCredential, ks}, args...)...)
	}
	switch {
	case n == 0:
		return bad("在文件的 proxies 里找不到")
	case n > 1:
		return bad("在文件的 proxies 里有重复")
	}
	if s, _ := match["status"].(string); s != "" && s != "active" {
		return bad("不是启用状态（%s）", s)
	}
	if v, has := match["expires_at"]; has && v != nil {
		return bad("有到期时间，请换成不过期的代理")
	}
	if s, _ := match["fallback_mode"].(string); s != "" && s != "none" {
		return bad("配了回退策略（%s），不能导入", s)
	}
	scheme, _ := match["protocol"].(string)
	host, _ := match["host"].(string)
	port, _ := match["port"].(float64)
	if scheme == "socks5" {
		scheme = "socks5h"
	}
	switch {
	case scheme != "http" && scheme != "https" && scheme != "socks5h":
		return bad("的协议 %q 不支持", scheme)
	case strings.TrimSpace(host) == "":
		return bad("没有主机")
	case port < 1 || port > 65535 || port != math.Trunc(port):
		return bad("的端口不对")
	}
	u := &url.URL{Scheme: scheme, Host: net.JoinHostPort(strings.TrimSpace(host), strconv.Itoa(int(port)))}
	user, _ := match["username"].(string)
	pass, _ := match["password"].(string)
	switch {
	case pass != "":
		u.User = url.UserPassword(user, pass)
	case user != "":
		u.User = url.User(user)
	}
	return u.String(), true, nil
}

// importEntry 取出凭据里的账号条目（JSON 对象）和它所在的文档：和 parseImport 一样认 {"data":{"accounts":[…]}}、
// {"accounts":[…]}、按平台分组的 documents 和数组（只有一项时），否则整个对象就是条目。不是 JSON 对象时 entry 为 nil。
func importEntry(raw string) (entry, doc map[string]any) {
	var v any
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &v) != nil {
		return nil, nil
	}
	if m, ok := v.(map[string]any); ok {
		doc, _ = flattenDocuments(m).(map[string]any)
		if d, ok := doc["data"].(map[string]any); ok && d["accounts"] != nil {
			doc = d
		}
		if list, ok := doc["accounts"].([]any); ok {
			v = list
		}
	}
	if list, ok := v.([]any); ok {
		if len(list) != 1 {
			return nil, nil
		}
		v = list[0]
	}
	entry, _ = v.(map[string]any)
	return entry, doc
}

// flattenDocuments 把按平台分组的账号文件（{"version":1,"documents":[{"provider":"openai","accounts":[…]}]}，别的网关
// 导出的）摊平成 {"accounts":[…]}：条目带上所在文档的 provider（条目自己有的不覆盖），别的平台的由 checkImportKind
// 拒绝；没有 accounts 数组的文档（扩展平台的自定义文档）算一个只有 provider 的条目。不是这种文件时原样返回。
func flattenDocuments(m map[string]any) any {
	docs, ok := m["documents"].([]any)
	if !ok {
		return m
	}
	var accounts []any
	for _, d := range docs {
		doc, _ := d.(map[string]any)
		provider := doc["provider"]
		list, ok := doc["accounts"].([]any)
		if !ok {
			accounts = append(accounts, map[string]any{"provider": provider})
			continue
		}
		for _, x := range list {
			entry, ok := x.(map[string]any)
			if !ok {
				accounts = append(accounts, x)
				continue
			}
			if _, has := entry["provider"]; !has {
				entry["provider"] = provider
			}
			accounts = append(accounts, entry)
		}
	}
	return map[string]any{"accounts": accounts}
}

// checkImportKind 拒绝不是 ChatGPT 账号登录凭据的条目：API Key 账号（type 或 authentication_kind 是 apikey）、
// Sign in with ChatGPT（SIWC）的授权（第三方应用的令牌，用的是 OpenAI 平台接口，不是 Codex 后端）、
// 别的平台的账号（platform 或 provider 不是 openai、codex）。
func checkImportKind(entry map[string]any) error {
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := entry[k].(string); ok && s != "" {
				return strings.ToLower(s)
			}
		}
		return ""
	}
	switch str("authentication_kind", "authenticationKind", "type") {
	case "api_key", "apikey":
		return fmt.Errorf("%w：这是 API Key 账号，只能导入 ChatGPT 账号的登录凭据", upstream.ErrInvalidCredential)
	case "siwc":
		return fmt.Errorf("%w：这是 Sign in with ChatGPT 授权，不是 Codex 的登录凭据", upstream.ErrInvalidCredential)
	}
	if p := str("platform", "provider"); p != "" && p != "openai" && p != "codex" {
		return fmt.Errorf("%w：不是 OpenAI 账号（%s）", upstream.ErrInvalidCredential, p)
	}
	return nil
}
