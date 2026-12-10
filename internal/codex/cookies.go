package codex

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// 生成请求的 Cookie：官方 CLI 把 chatgpt.com 发的 Cookie 存下来，生成请求（HTTP 和 WebSocket 握手）带回去（实抓见过
// __cf_bm、_cfuvid 和负载均衡的 __oailb、__cflb）。这里按账号记在内存里，只记 Cloudflare 的机器人管理、访客标识、
// 人机验证通过的标记和设备标识，负载均衡的粘性 Cookie 不记（同一对话的路由靠轮次状态）。重启后丢掉，上游会重新发。
// 控制面请求（模型目录、额度）不带（模型目录的实抓里没有 Cookie）。

// keptCookies 是记下并带回的 Cookie 名。
var keptCookies = map[string]bool{"__cf_bm": true, "_cfuvid": true, "cf_clearance": true, "oai-did": true}

// cookieLimit 是最多记多少个账号的 Cookie，超过时清掉过期的，还多就随机清掉十分之一。
const cookieLimit = 20_000

type cookieJar struct {
	mu sync.Mutex
	m  map[int64]map[string]jarCookie
}

type jarCookie struct {
	value   string
	expires time.Time // 零值是会话 Cookie，直到被替换
}

// note 记下响应头 h 里 Set-Cookie 发的、要记的 Cookie；Max-Age 小于 0 或已过期的删掉。
func (j *cookieJar) note(account int64, h http.Header, now time.Time) {
	if len(h.Values("Set-Cookie")) == 0 {
		return
	}
	cookies := (&http.Response{Header: h}).Cookies()
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		if !keptCookies[c.Name] {
			continue
		}
		if j.m == nil {
			j.m = map[int64]map[string]jarCookie{}
		}
		if len(j.m) >= cookieLimit && j.m[account] == nil {
			j.trim(now)
		}
		acc := j.m[account]
		if acc == nil {
			acc = map[string]jarCookie{}
			j.m[account] = acc
		}
		var exp time.Time
		switch {
		case c.MaxAge < 0:
			delete(acc, c.Name)
			continue
		case c.MaxAge > 0:
			exp = now.Add(time.Duration(c.MaxAge) * time.Second)
		case !c.Expires.IsZero():
			exp = c.Expires
		}
		if !exp.IsZero() && !exp.After(now) {
			delete(acc, c.Name)
			continue
		}
		acc[c.Name] = jarCookie{value: c.Value, expires: exp}
	}
}

// trim 清掉所有账号过期的 Cookie 和空账号，还超过上限就随机清掉十分之一。调用方持有锁。
func (j *cookieJar) trim(now time.Time) {
	for id, acc := range j.m {
		for name, c := range acc {
			if !c.expires.IsZero() && !c.expires.After(now) {
				delete(acc, name)
			}
		}
		if len(acc) == 0 {
			delete(j.m, id)
		}
	}
	for id := range j.m {
		if len(j.m) < cookieLimit*9/10 {
			break
		}
		delete(j.m, id)
	}
}

// header 返回账号要带的 Cookie 头（按名字排序），没有时为空。
func (j *cookieJar) header(account int64, now time.Time) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	acc := j.m[account]
	names := make([]string, 0, len(acc))
	for name, c := range acc {
		if !c.expires.IsZero() && !c.expires.After(now) {
			delete(acc, name)
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + "=" + acc[name].value
	}
	return strings.Join(parts, "; ")
}
