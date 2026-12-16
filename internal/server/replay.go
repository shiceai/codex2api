package server

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/relay"
)

// 补回推理（Chat Completions、Anthropic Messages，见 convert.Replay）：记下每次回复的上游原始输出（推理、条目 ID 等），
// 客户端下一轮带回这条回复时换回去。按 API Key 分开，只在内存里：总量上限 replayLimit，闲置 replayTTL 过期（每轮都会用到
// 前面各轮的记录，对话进行中不会过期），重启后丢失（之后这个对话的推理补不回来，照常能用）。

const (
	replayLimit = 64 << 20
	replayTTL   = 2 * time.Hour
	// replayItemCost 是每个条目在字节数之外估的内存开销。
	replayItemCost = 64
)

type replayCache struct {
	mu    sync.Mutex
	order *list.List // 最近用过的在前
	byKey map[convert.Digest]*list.Element
	size  int
	now   func() time.Time
}

type replayEntry struct {
	key   convert.Digest
	items []json.RawMessage
	size  int
	used  time.Time
}

func newReplayCache() *replayCache {
	return &replayCache{order: list.New(), byKey: map[convert.Digest]*list.Element{}, now: time.Now}
}

// scopedReplayKey 把 API Key 拼进键里，不同 Key 的对话互不相通。
func scopedReplayKey(keyID int64, key convert.Digest) convert.Digest {
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], uint64(keyID))
	h := sha256.New()
	h.Write(id[:])
	h.Write(key[:])
	var out convert.Digest
	h.Sum(out[:0])
	return out
}

// apply 把请求历史里认得出的回复换回上游的原始输出（改 req.Body，换了几条记在 req.Replayed），返回这次 input 的摘要；
// ok 为 false 时不用记这次的回复。
func (c *replayCache) apply(req *relay.Request) (end convert.Digest, ok bool) {
	body, end, n, ok := convert.Replay(req.Body, func(key convert.Digest) []json.RawMessage {
		return c.get(req.APIKeyID, key)
	})
	if n > 0 {
		req.Body, req.Replayed = body, n
	}
	return end, ok
}

// remember 记下一次回复：end 是这次请求的 input 的摘要（见 apply），output 是上游的原始输出。
func (c *replayCache) remember(keyID int64, end convert.Digest, output []json.RawMessage) {
	key, items, ok := convert.ReplayEntry(end, output)
	if !ok {
		return
	}
	size := 0
	for _, it := range items {
		size += len(it) + replayItemCost
	}
	if size > replayLimit/8 {
		slog.Debug("回复太大，不记下补回推理用的原始输出", "bytes", size)
		return
	}
	c.put(scopedReplayKey(keyID, key), items, size)
}

func (c *replayCache) get(keyID int64, key convert.Digest) []json.RawMessage {
	k := scopedReplayKey(keyID, key)
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.byKey[k]
	if el == nil {
		return nil
	}
	e := el.Value.(*replayEntry)
	now := c.now()
	if now.Sub(e.used) > replayTTL {
		c.remove(el)
		return nil
	}
	e.used = now
	c.order.MoveToFront(el)
	return e.items
}

func (c *replayCache) put(key convert.Digest, items []json.RawMessage, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if el := c.byKey[key]; el != nil {
		c.remove(el)
	}
	c.byKey[key] = c.order.PushFront(&replayEntry{key: key, items: items, size: size, used: now})
	c.size += size
	for back := c.order.Back(); back != nil; back = c.order.Back() {
		if c.size <= replayLimit && now.Sub(back.Value.(*replayEntry).used) <= replayTTL {
			break
		}
		c.remove(back)
	}
}

func (c *replayCache) remove(el *list.Element) {
	e := el.Value.(*replayEntry)
	c.order.Remove(el)
	delete(c.byKey, e.key)
	c.size -= e.size
}
