package relay

import (
	"container/list"
	"context"
	"crypto/sha256"
	"log/slog"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

// 思考文字的显示：照官方，新模型（Opus 4.7 及以后、Sonnet 5 及以后等）不写 thinking.display 时不把思考文字回给客户端，
// 只给签名（见 kiro.Request.OmitsThinking）；"始终返回思考摘要"打开时（设置 → 请求处理，默认关）总是带上。
// 客户端下一轮回传"空文字 + 签名"，而 Kiro 回放思考要文字和签名都在，所以网关按"API Key + 签名"在内存里存下省掉的文字，
// 回传时补回（kiro.RestoreThinking）。1 小时没用就过期，总量封顶，超了先丢最久没用的；重启后清空，那一轮不回放思考，
// 和客户端丢掉思考时一样。

const (
	thinkingTTL      = time.Hour
	thinkingMaxBytes = 32 << 20
)

// SetShowThinking 开关"始终返回思考摘要"，立即生效。
func (r *Relay) SetShowThinking(on bool) {
	r.showThinking.Store(on)
}

// ShowsThinking 报告"始终返回思考摘要"是否开着。
func (r *Relay) ShowsThinking() bool {
	return r.showThinking.Load()
}

// restoreThinking 在转换请求前补回客户端省掉的思考文字（只查这个 API Key 存下的）。
func (r *Relay) restoreThinking(ctx context.Context, req *Request) {
	if req.APIKeyID == 0 {
		return
	}
	restored, missed := kiro.RestoreThinking(req.Messages, func(sig string) (string, bool) { return r.thinking.get(req.APIKeyID, sig) })
	if restored > 0 || missed > 0 {
		slog.DebugContext(ctx, "补回省掉的思考文字", "restored", restored, "missed", missed)
	}
}

// setThinkingDisplay 在转换请求后按设置决定回给客户端的思考块带不带文字，不带时把文字存下。
func (r *Relay) setThinkingDisplay(req *Request) {
	b := req.built
	if r.showThinking.Load() {
		b.ShowThinking()
	}
	if b.OmitsThinking() {
		key := req.APIKeyID
		b.SetThinkingSink(func(sig, text string) { r.thinking.put(key, sig, text) })
	}
}

// thinkingCache 是省掉的思考文字：键是 API Key 和签名的摘要，最近用的在前。
type thinkingCache struct {
	mu    sync.Mutex
	items map[thinkingKey]*list.Element
	order *list.List
	bytes int
	limit int
	now   func() time.Time
}

type thinkingKey struct {
	apiKey int64
	sig    [sha256.Size]byte
}

type thinkingEntry struct {
	key     thinkingKey
	text    string
	expires time.Time
}

func newThinkingCache(limit int) *thinkingCache {
	return &thinkingCache{items: map[thinkingKey]*list.Element{}, order: list.New(), limit: limit, now: time.Now}
}

func (c *thinkingCache) size(e *thinkingEntry) int { return len(e.text) + 64 }

func (c *thinkingCache) put(apiKey int64, sig, text string) {
	if sig == "" || text == "" {
		return
	}
	k := thinkingKey{apiKey: apiKey, sig: sha256.Sum256([]byte(sig))}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.remove(el)
	}
	e := &thinkingEntry{key: k, text: text, expires: now.Add(thinkingTTL)}
	c.items[k] = c.order.PushFront(e)
	c.bytes += c.size(e)
	// 先丢过期的，再按总量丢最久没用的（至少留下刚放进去的这条）。
	for el := c.order.Back(); el != nil && c.order.Len() > 1; el = c.order.Back() {
		old := el.Value.(*thinkingEntry)
		if old.expires.After(now) && c.bytes <= c.limit {
			break
		}
		c.remove(el)
	}
}

func (c *thinkingCache) get(apiKey int64, sig string) (string, bool) {
	k := thinkingKey{apiKey: apiKey, sig: sha256.Sum256([]byte(sig))}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if !ok {
		return "", false
	}
	e := el.Value.(*thinkingEntry)
	if !e.expires.After(now) {
		c.remove(el)
		return "", false
	}
	e.expires = now.Add(thinkingTTL)
	c.order.MoveToFront(el)
	return e.text, true
}

func (c *thinkingCache) remove(el *list.Element) {
	e := el.Value.(*thinkingEntry)
	c.order.Remove(el)
	delete(c.items, e.key)
	c.bytes -= c.size(e)
}
