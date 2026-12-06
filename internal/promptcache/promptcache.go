// Package promptcache 模拟官方 API 的提示缓存。Kiro 上游自己做缓存，但不报 Claude 模型的缓存读写数（见设计说明的
// 实测）；下游按官方价计费时却要 cache_read_input_tokens、cache_creation_input_tokens，全按普通输入报的话，长会话的
// 费用比官方高一个数量级。这里按官方规则算出"客户端直接调官方 API 时会报的数"：
//   - 前缀按 tools → system → messages 的顺序逐块累积哈希，范围是 API Key（官方按组织共享）加模型（官方按模型分开）；
//   - 断点是客户端的 cache_control（工具定义、system 块、消息块）和顶层的自动断点（放在最后一个能缓存的块上），
//     前缀不够模型的最小长度时不缓存；
//   - 读：每个断点往前回看 20 个位置（连续的 tool_use、连续的 tool_result 各算一个位置），取最长的命中前缀，命中续期；
//   - 写：命中之后到最后一个断点的部分，按断点的 TTL 分 5 分钟和 1 小时（1 小时的断点在前）；
//   - 失效分层：换模型、改工具定义全部失效；改 tool_choice、图片有无、思考参数只让消息部分失效；
//   - 上游开始返回后才写入（Commit），失败的不写。
//
// token 数是本地估算，调用方按比例拆到上游的真实总量上（见 kiro.CacheShares）。
package promptcache

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/kiro"
)

const (
	// lookback 是每个断点往前找命中的位置数（官方 20）。
	lookback = 20
	// imageTokens 是一张图片或一个文档按多少 token 估（本地估算不看图片尺寸）。
	imageTokens = 1500
	// DefaultLimit 是缓存表最多存的条目数，超过时先清掉过期的，仍超过再随机丢掉一成。
	DefaultLimit = 200_000
	ttl5m        = 5 * time.Minute
	ttl1h        = time.Hour
)

type key [16]byte

type entry struct {
	expires int64 // Unix 毫秒
	ttl     int64 // 毫秒，命中时按它续期
}

// Cache 是按前缀记的缓存表，并发安全。
type Cache struct {
	mu      sync.Mutex
	entries map[key]entry
	limit   int
}

// New 返回空的缓存表，limit 为 0 时用 DefaultLimit。
func New(limit int) *Cache {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return &Cache{entries: map[key]entry{}, limit: limit}
}

// Len 返回缓存表里的条目数（含已过期还没清掉的）。
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Plan 是一次请求的模拟结果。Total、Read、Write、Write1h 是本地估算的 token：整个输入、命中的前缀、写入的 5 分钟和
// 1 小时部分。请求成功后调用 Cache.Commit 才写入缓存表。
type Plan struct {
	Total, Read, Write, Write1h int

	start  time.Time
	renew  *key
	writes []pendingWrite
}

type pendingWrite struct {
	key key
	ttl time.Duration
}

// Shares 返回各部分在输入里的占比。
func (p *Plan) Shares() kiro.CacheShares {
	s := kiro.CacheShares{On: true}
	if p.Total > 0 {
		t := float64(p.Total)
		s.Read, s.Write, s.Write1h = float64(p.Read)/t, float64(p.Write)/t, float64(p.Write1h)/t
	}
	return s
}

// position 是前缀里的一个位置：一个内容块，或合并后的一串连续 tool_use / tool_result。
type position struct {
	key      key           // 到这一位置为止的前缀
	tokens   int           // 到这一位置末尾的累计估算 token
	ttl      time.Duration // 这一位置上的断点，0 表示没有
	eligible bool          // 能放自动断点：文字、图片、文档、工具调用和结果（思考块、空文字不能）
	kind     string
	msg      int // 所在消息的下标，tools、system 为 -1
}

// Plan 按 scope（API Key）、model（发给上游的模型 ID）算一次请求的缓存读写，只读缓存表。
func (c *Cache) Plan(scope, model string, req *kiro.MessagesRequest, now time.Time) *Plan {
	ps := positions(scope, model, req)
	if len(ps) == 0 {
		return nil
	}
	p := &Plan{Total: ps[len(ps)-1].tokens, start: now}
	if auto := ttlOf(req.CacheControl); auto > 0 {
		for i := len(ps) - 1; i >= 0; i-- {
			if ps[i].eligible {
				if ps[i].ttl == 0 {
					ps[i].ttl = auto
				}
				break
			}
		}
	}
	minimum := MinTokens(model)
	var marks []int
	for i, pos := range ps {
		if pos.ttl > 0 && pos.tokens >= minimum {
			marks = append(marks, i)
		}
	}
	if len(marks) == 0 {
		return p
	}

	hit := -1
	nowMs := now.UnixMilli()
	c.mu.Lock()
	for _, b := range marks {
		for j := b; j >= max(0, b-lookback+1) && j > hit; j-- {
			if e, ok := c.entries[ps[j].key]; ok && e.expires > nowMs {
				hit = j
				break
			}
		}
	}
	c.mu.Unlock()

	if hit >= 0 {
		p.Read = ps[hit].tokens
		k := ps[hit].key
		p.renew = &k
	}
	last := marks[len(marks)-1]
	if last <= hit {
		return p
	}
	// 写入从命中处到最后一个断点；1 小时的断点在前，到最后一个 1 小时断点为止按 1 小时算，之后按 5 分钟。
	write1hEnd := p.Read
	for _, b := range marks {
		if b > hit && ps[b].ttl == ttl1h {
			write1hEnd = ps[b].tokens
		}
		if b > hit {
			p.writes = append(p.writes, pendingWrite{key: ps[b].key, ttl: ps[b].ttl})
		}
	}
	p.Write1h = write1hEnd - p.Read
	p.Write = ps[last].tokens - write1hEnd
	return p
}

// Commit 在请求成功后写入缓存表：命中的条目续期，新断点写入。时长从请求开始时算（官方如此）。
func (c *Cache) Commit(p *Plan) {
	if p == nil || (p.renew == nil && len(p.writes) == 0) {
		return
	}
	start := p.start.UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.renew != nil {
		if e, ok := c.entries[*p.renew]; ok {
			e.expires = max(e.expires, start+e.ttl)
			c.entries[*p.renew] = e
		}
	}
	for _, w := range p.writes {
		e := entry{expires: start + w.ttl.Milliseconds(), ttl: w.ttl.Milliseconds()}
		if old, ok := c.entries[w.key]; !ok || old.expires < e.expires {
			c.entries[w.key] = e
		}
	}
	if len(c.entries) > c.limit {
		c.evict(time.Now().UnixMilli())
	}
}

// evict 清掉过期的条目，仍超过上限时随机丢掉一成。调用方持有锁。
func (c *Cache) evict(nowMs int64) {
	for k, e := range c.entries {
		if e.expires <= nowMs {
			delete(c.entries, k)
		}
	}
	drop := len(c.entries) - c.limit*9/10
	for k := range c.entries {
		if drop <= 0 {
			break
		}
		delete(c.entries, k)
		drop--
	}
}

// positions 把请求按 tools → system → messages 展开成位置，逐块累积哈希。
func positions(scope, model string, req *kiro.MessagesRequest) []position {
	h := sha256.New()
	writeField(h, []byte(scope))
	writeField(h, []byte(model))
	var out []position
	cum := 0
	add := func(kind string, msg int, sig []byte, tokens int, cc *kiro.CacheControl, eligible bool) {
		writeField(h, sig)
		cum += tokens
		var k key
		copy(k[:], h.Sum(nil))
		ttl := ttlOf(cc)
		if n := len(out); n > 0 && msg >= 0 && out[n-1].msg == msg && out[n-1].kind == kind && (kind == "tool_use" || kind == "tool_result") {
			last := &out[n-1]
			last.key, last.tokens, last.ttl = k, cum, max(last.ttl, ttl)
			return
		}
		out = append(out, position{key: k, tokens: cum, ttl: ttl, eligible: eligible, kind: kind, msg: msg})
	}

	for _, t := range req.Tools {
		cc := t.CacheControl
		t.CacheControl = nil
		raw, _ := json.Marshal(t)
		add("tool", -1, raw, kiro.EstimateTokens(string(raw)), cc, true)
	}
	writeField(h, []byte("system"))
	for _, b := range req.System {
		add("system", -1, blockSignature("system", b), blockTokens(b), b.CacheControl, b.Type == "text" && b.Text != "")
	}
	// 只让消息部分失效的参数放在消息部分开头：tool_choice、思考参数、有没有图片。
	header, _ := json.Marshal(struct {
		ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
		Thinking   *kiro.Thinking  `json:"thinking,omitempty"`
		Effort     string          `json:"effort,omitempty"`
		Images     bool            `json:"images"`
	}{compact(req.ToolChoice), req.Thinking, effortOf(req), hasImages(req)})
	writeField(h, header)
	for i, m := range req.Messages {
		for _, b := range m.Content {
			add(b.Type, i, blockSignature(m.Role, b), blockTokens(b), b.CacheControl, eligible(b))
		}
	}
	return out
}

// writeField 写入带长度前缀的一段，避免拼接产生歧义。
func writeField(h hash.Hash, b []byte) {
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}

// blockSignature 是一块的内容签名：角色加块的 JSON（去掉 cache_control，断点移动不改前缀）。
func blockSignature(role string, b kiro.Block) []byte {
	b.CacheControl = nil
	raw, _ := json.Marshal(b)
	return append([]byte(role+"\x00"), raw...)
}

func blockTokens(b kiro.Block) int {
	switch b.Type {
	case "image", "document":
		return imageTokens
	case "thinking":
		return kiro.EstimateTokens(b.Thinking)
	case "redacted_thinking":
		return len(b.Data) / 4
	case "tool_use":
		return kiro.EstimateTokens(b.Name + string(b.Input))
	case "tool_result":
		return resultTokens(b.ResultContent)
	default:
		return kiro.EstimateTokens(b.Text)
	}
}

// resultTokens 估算工具结果：字符串按文字算，块数组里的图片按 imageTokens 算（不按 base64 的长度）。
func resultTokens(raw json.RawMessage) int {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return kiro.EstimateTokens(s)
	}
	var blocks []kiro.Block
	if json.Unmarshal(raw, &blocks) != nil {
		return kiro.EstimateTokens(string(raw))
	}
	n := 0
	for _, b := range blocks {
		n += blockTokens(b)
	}
	return n
}

func eligible(b kiro.Block) bool {
	switch b.Type {
	case "image", "document", "tool_use", "tool_result":
		return true
	case "text":
		return b.Text != ""
	}
	return false
}

var imageInResult = regexp.MustCompile(`"type"\s*:\s*"image"`)

func hasImages(req *kiro.MessagesRequest) bool {
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == "image" || (b.Type == "tool_result" && imageInResult.Match(b.ResultContent)) {
				return true
			}
		}
	}
	return false
}

func effortOf(req *kiro.MessagesRequest) string {
	if req.OutputConfig != nil {
		return req.OutputConfig.Effort
	}
	return ""
}

func compact(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	out, _ := json.Marshal(v)
	return out
}

// ttlOf 返回断点的 TTL：type 为 ephemeral 时 5 分钟，ttl 写 1h 时 1 小时；不是断点为 0。
func ttlOf(cc *kiro.CacheControl) time.Duration {
	if cc == nil || cc.Type != "ephemeral" {
		return 0
	}
	if cc.TTL == "1h" {
		return ttl1h
	}
	return ttl5m
}

var claudeModel = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable|mythos)-(\d+)(?:[.-](\d+))?`)

// MinTokens 返回模型能缓存的最短前缀（官方文档，2026-12）：5.5 代、Opus 5、Fable、Mythos 512；Opus 4.8、Sonnet 5、
// Sonnet 4.x、Opus 4/4.1 1024；Opus 4.7、Haiku 3.5 2048；Opus 4.5/4.6、Haiku 4.5 4096；认不出的按 1024。
func MinTokens(model string) int {
	m := claudeModel.FindStringSubmatch(model)
	if m == nil {
		return 1024
	}
	family, version := m[1], m[2]
	if m[3] != "" {
		version += "." + m[3]
	}
	switch {
	case family == "fable" || family == "mythos":
		return 512
	case version == "5.5", family == "opus" && version == "5":
		return 512
	case family == "opus" && version == "4.7", family == "haiku" && version == "3.5":
		return 2048
	case family == "opus" && (version == "4.5" || version == "4.6"), family == "haiku" && version == "4.5":
		return 4096
	}
	return 1024
}

// IsClaude 报告模型是不是 Claude（只模拟 Claude：其它模型上游报真实的缓存读写数）。
func IsClaude(model string) bool { return claudeModel.MatchString(model) }

// 缓存表的文件格式：魔数、条目数，之后每条是 16 字节前缀哈希、8 字节过期时间、8 字节 TTL（毫秒，小端）。
var magic = [4]byte{'P', 'C', 'v', '1'}

// Save 把没过期的条目写进 path（先写临时文件再改名），返回写入的条数。
func (c *Cache) Save(path string) (int, error) {
	nowMs := time.Now().UnixMilli()
	c.mu.Lock()
	keys := make([]key, 0, len(c.entries))
	vals := make([]entry, 0, len(c.entries))
	for k, e := range c.entries {
		if e.expires > nowMs {
			keys = append(keys, k)
			vals = append(vals, e)
		}
	}
	c.mu.Unlock()

	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	w := bufio.NewWriter(f)
	_, _ = w.Write(magic[:])
	_ = binary.Write(w, binary.LittleEndian, uint32(len(keys)))
	for i, k := range keys {
		_, _ = w.Write(k[:])
		_ = binary.Write(w, binary.LittleEndian, vals[i].expires)
		_ = binary.Write(w, binary.LittleEndian, vals[i].ttl)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return 0, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return len(keys), os.Rename(tmp, path)
}

// Load 读回 path 里没过期的条目，返回读入的条数；文件不存在时返回 0、nil。
func (c *Cache) Load(path string) (int, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var head [4]byte
	var n uint32
	if _, err := io.ReadFull(r, head[:]); err != nil || head != magic {
		return 0, fmt.Errorf("promptcache: %s 不是缓存表文件", path)
	}
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return 0, err
	}
	nowMs := time.Now().UnixMilli()
	loaded := 0
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := uint32(0); i < n; i++ {
		var k key
		var e entry
		if _, err := io.ReadFull(r, k[:]); err != nil {
			return loaded, err
		}
		if err := binary.Read(r, binary.LittleEndian, &e.expires); err != nil {
			return loaded, err
		}
		if err := binary.Read(r, binary.LittleEndian, &e.ttl); err != nil {
			return loaded, err
		}
		if e.expires > nowMs && len(c.entries) < c.limit {
			c.entries[k] = e
			loaded++
		}
	}
	return loaded, nil
}
