package codex

import (
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// 生成请求的 Cookie：官方 CLI 把 chatgpt.com 发的 Cookie 存下来，生成请求（HTTP 和 WebSocket 握手）带回去。实抓里
// 带的是负载均衡的 __oailb、__cflb 和 Cloudflare 的 __cf_bm、_cfuvid 四个，顺序不按名字：一次运行里不变，换新
// Cookie 后、不同运行之间会变（Cookie 存在哈希表里）。这里按账号记在内存里，只记这四个和人机验证通过的标记、设备标识，
// 每个账号的顺序随机定，新加的 Cookie 放在随机位置，之后不变。重启后丢掉，上游会重新发。
// 控制面请求（模型目录、额度）不带（实抓里没有 Cookie）。

// keptCookies 是记下并带回的 Cookie 名。
var keptCookies = map[string]bool{"__oailb": true, "__cflb": true, "__cf_bm": true, "_cfuvid": true, "cf_clearance": true, "oai-did": true}

// cookieLimit 是最多记多少个账号的 Cookie，超过时清掉过期的，还多就随机清掉十分之一。
const cookieLimit = 20_000

type cookieJar struct {
	mu sync.Mutex
	m  map[int64]*accountCookies
}

// accountCookies 是一个账号的 Cookie 和带回时的顺序（order 和 m 的名字相同）。
type accountCookies struct {
	m     map[string]jarCookie
	order []string
}

// set 记下一个 Cookie：新名字插在 order 的随机位置，已有的只换值。
func (a *accountCookies) set(name string, c jarCookie) {
	if _, ok := a.m[name]; !ok {
		a.order = slices.Insert(a.order, rand.IntN(len(a.order)+1), name)
	}
	a.m[name] = c
}

// remove 删掉一个 Cookie。
func (a *accountCookies) remove(name string) {
	if _, ok := a.m[name]; !ok {
		return
	}
	delete(a.m, name)
	a.order = slices.DeleteFunc(a.order, func(n string) bool { return n == name })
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
			j.m = map[int64]*accountCookies{}
		}
		if len(j.m) >= cookieLimit && j.m[account] == nil {
			j.trim(now)
		}
		acc := j.m[account]
		if acc == nil {
			acc = &accountCookies{m: map[string]jarCookie{}}
			j.m[account] = acc
		}
		var exp time.Time
		switch {
		case c.MaxAge < 0:
			acc.remove(c.Name)
			continue
		case c.MaxAge > 0:
			exp = now.Add(time.Duration(c.MaxAge) * time.Second)
		case !c.Expires.IsZero():
			exp = c.Expires
		}
		if !exp.IsZero() && !exp.After(now) {
			acc.remove(c.Name)
			continue
		}
		acc.set(c.Name, jarCookie{value: c.Value, expires: exp})
	}
}

// trim 清掉所有账号过期的 Cookie 和空账号，还超过上限就随机清掉十分之一。调用方持有锁。
func (j *cookieJar) trim(now time.Time) {
	for id, acc := range j.m {
		for name, c := range acc.m {
			if !c.expires.IsZero() && !c.expires.After(now) {
				acc.remove(name)
			}
		}
		if len(acc.m) == 0 {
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

// header 返回账号要带的 Cookie 头（按账号记下的顺序），没有时为空。
func (j *cookieJar) header(account int64, now time.Time) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	acc := j.m[account]
	if acc == nil {
		return ""
	}
	parts := make([]string, 0, len(acc.order))
	for _, name := range slices.Clone(acc.order) {
		c := acc.m[name]
		if !c.expires.IsZero() && !c.expires.After(now) {
			acc.remove(name)
			continue
		}
		parts = append(parts, name+"="+c.value)
	}
	return strings.Join(parts, "; ")
}
