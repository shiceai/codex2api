package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/store"
)

// 会话粘性：同一对话优先用上次的账号。上游的隐式缓存按账号，换号就命中不了；绑了代理时还会在几个出口之间跳。
//
// 对话按"API Key + 请求的模型名 + 会话标识"认：会话标识由入站给（Claude Code 的会话头、X-Session-Id、
// prompt_cache_key，见 Request.Session），没有时按对话开头的内容（Request.ContentKey），也没有时不粘。记下对话绑定的账号。只在内存里，闲置超过 Policy.StickyTTL 失效，最多 affinityLimit
// 个对话，重启后清空（对话重新选号）。
//
// 绑定的账号这次接不了时换号：它在 pool.HoldWindow 内能恢复（并发满、短冷却、代理暂停）就只是临时借号，
// 绑定不变，下个请求回到它；恢复不了（停用、额度耗尽、长冷却、额度低于避让阈值等）才改绑到这次成功的账号。
// 严格方式下它只是并发已满时先等它的名额（最多 Policy.SlotWait），等不到再临时借号。
//
// 会话里的子线程（Request.Thread，如 Codex CLI 的子代理）不分模型跟着对话的账号走，同生图一样只借用：接不了时临时借号，
// 不改对话的绑定；对话还没有绑定时由它绑上。主对话按模型记绑定，这个模型还没有绑定时（中途换了模型、子线程先发了请求）
// 先用对话正在用的账号（见 boundAccount）。

// 会话粘性的方式（Policy.Sticky）。
const (
	StickyOff       = "off"       // 关闭：每个请求按选号方式选账号
	StickyPreferred = "preferred" // 优先：绑定的账号暂时接不了时临时借号，不改绑
	StickyStrict    = "strict"    // 严格：在优先的基础上，绑定的账号并发已满时先等它的名额
)

// affinityLimit 是最多记住的对话数。
const affinityLimit = 50_000

// 会话粘性的结果（用量详情里的 affinity.result）。
const (
	AffinityHit      = "hit"      // 沿用绑定的账号
	AffinityDiverted = "diverted" // 绑定的账号暂时接不了，临时借了别的账号，绑定不变（原因见 pool.Affinity*）
	AffinitySwitched = "switched" // 绑定的账号恢复不了，换号并改绑到新账号（原因见 pool.Affinity*）
	AffinityNew      = "new"      // 新对话：没有记录，或已经过期
)

type affinityEntry struct {
	accountID int64
	used      time.Time
}

// affinityStore 是对话到账号的记录，可并发使用。
type affinityStore struct {
	mu      sync.Mutex
	entries map[string]affinityEntry
	limit   int
}

func newAffinityStore(limit int) *affinityStore {
	return &affinityStore{entries: map[string]affinityEntry{}, limit: limit}
}

// get 返回对话上次用的账号；没有记录或闲置超过 ttl 时返回 0。
func (s *affinityStore) get(key string, now time.Time, ttl time.Duration) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return 0
	}
	if now.Sub(e.used) > ttl {
		delete(s.entries, key)
		return 0
	}
	return e.accountID
}

// set 记下对话这次用的账号。
func (s *affinityStore) set(key string, accountID int64, now time.Time, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, accountID, now, ttl)
}

// add 只在对话还没有绑定（或已过期）时记下账号，已有的绑定只续期、账号不变。
func (s *affinityStore) add(key string, accountID int64, now time.Time, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok && now.Sub(e.used) <= ttl {
		e.used = now
		s.entries[key] = e
		return
	}
	s.put(key, accountID, now, ttl)
}

// put 写入绑定（调用方持锁）。满了先清过期的，还满就清掉最久没用的十分之一。
func (s *affinityStore) put(key string, accountID int64, now time.Time, ttl time.Duration) {
	if _, ok := s.entries[key]; !ok && len(s.entries) >= s.limit {
		for k, e := range s.entries {
			if now.Sub(e.used) > ttl {
				delete(s.entries, k)
			}
		}
		if len(s.entries) >= s.limit {
			keys := make([]string, 0, len(s.entries))
			for k := range s.entries {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool { return s.entries[keys[i]].used.Before(s.entries[keys[j]].used) })
			for _, k := range keys[:max(len(keys)/10, 1)] {
				delete(s.entries, k)
			}
		}
	}
	s.entries[key] = affinityEntry{accountID: accountID, used: now}
}

// touch 续期对话的绑定，账号不变（临时借号成功时用）；没有记录时什么都不做。
func (s *affinityStore) touch(key string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok {
		e.used = now
		s.entries[key] = e
	}
}

// affinityKey 返回请求所属对话的粘性键和认对话的依据（store.Session*）：客户端给的会话标识，没给时按对话开头的内容，
// 都没有时不粘（返回空）。依据也进哈希，不同来源的标识不会撞在一起。生图、改图和子线程（Request.Thread）返回对话键
// （见 conversationKey），跟着对话正在用的账号。
func affinityKey(req Request) (key, source string) {
	if req.Op.Image() || req.Thread != "" {
		return conversationKey(req), req.SessionSource
	}
	id, source := req.Session, req.SessionSource
	if id == "" {
		id, source = req.ContentKey, store.SessionContent
	}
	if id == "" {
		return "", ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("key:%d", req.APIKeyID) + "\x00" + req.Model + "\x00" + source + "\x00" + id))
	return hex.EncodeToString(sum[:16]), source
}

// conversationKey 是不分模型和依据的对话键：生成成功时一起记下，生图、改图和子线程按它找对话正在用的账号（图片模型、
// 子线程的模型可能和对话的不同；Codex CLI 生图时带的会话 ID 就是对话的 prompt_cache_key），主对话换了模型时也先看它。
// 只认客户端给的会话标识，没有时返回空。
func conversationKey(req Request) string {
	if req.Session == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("conversation:%d", req.APIKeyID) + "\x00" + req.Session))
	return hex.EncodeToString(sum[:16])
}

// boundAccount 返回对话绑定的账号（0 表示没有）：先看粘性键 key；主对话的这个模型还没有绑定时再看对话键
// （见 conversationKey），沿用对话正在用的账号。按内容认的对话没有对话键。
func (r *Relay) boundAccount(req Request, key string, now time.Time, ttl time.Duration) int64 {
	if id := r.affinity.get(key, now, ttl); id != 0 {
		return id
	}
	if conv := conversationKey(req); conv != "" && conv != key {
		return r.affinity.get(conv, now, ttl)
	}
	return 0
}

// bindAffinity 在请求成功后记下对话用的账号：临时借号时绑定不变、只续期；其余（新对话、沿用、改绑）绑到这次的账号，
// 生成还一起记下对话键（见 conversationKey）。生图、改图只是借用对话的账号，不动绑定。子线程只在对话还没有绑定时绑上
// 对话键（这个会话后面的请求都跟着它），已有的绑定只续期、不改；选号时没有、完成前别的请求（如同时发的主对话预热）
// 绑上了的也不改。key 为空（不粘）时什么都不做。
func (r *Relay) bindAffinity(req Request, key string, d *store.UsageAffinity, accountID int64, ttl time.Duration) {
	if key == "" || req.Op.Image() {
		return
	}
	now := time.Now()
	if req.Thread != "" {
		if d != nil && d.Result == AffinityNew {
			r.affinity.add(key, accountID, now, ttl)
		} else {
			r.affinity.touch(key, now)
		}
		return
	}
	keys := []string{key}
	if conv := conversationKey(req); conv != "" {
		keys = append(keys, conv)
	}
	for _, k := range keys {
		if d != nil && d.Result == AffinityDiverted {
			r.affinity.touch(k, now)
		} else {
			r.affinity.set(k, accountID, now, ttl)
		}
	}
}

// waitPrefer 报告绑定的账号并发满时要不要先等它：严格方式才等，按内容认的对话不等（开头相同的不一定是同一个对话）。
func waitPrefer(p Policy, source string) bool {
	return p.Sticky == StickyStrict && source != store.SessionContent
}

// affinityDetail 是用量详情里的会话粘性：prefer 是绑定的账号（0 表示新对话），lease 是这次选中的账号，
// source 是认对话的依据。换了账号时按绑定的账号能否在 pool.HoldWindow 内接 need 恢复，分成临时借号和改绑；
// 绑定的账号已不在 scope 里（改了分组）算改绑。只借用的请求（borrow：生图、改图、子线程）不改绑，换了账号都是临时借号。
func (r *Relay) affinityDetail(scope pool.Scope, prefer int64, lease *pool.Lease, source string, need pool.Need, borrow bool) *store.UsageAffinity {
	switch {
	case prefer == 0:
		return &store.UsageAffinity{Result: AffinityNew, Source: source}
	case lease.Account.ID == prefer:
		return &store.UsageAffinity{Result: AffinityHit, Source: source}
	}
	result := AffinitySwitched
	if borrow || r.pool.RecoverableFor(scope, prefer, need, pool.HoldWindow) {
		result = AffinityDiverted
	}
	d := &store.UsageAffinity{Result: result, Reason: lease.Affinity, FromAccountID: prefer, Source: source}
	for _, a := range r.pool.Accounts() {
		if a.ID == prefer {
			d.FromAccount = a.Label()
		}
	}
	return d
}

// conversation 是交给上游适配的对话标识（见 conversationID）：子线程按自己的线程，其余按会话标识，没有会话标识时按对话
// 开头的内容（开头相同的不同对话会用同一个标识：适配复用连接时同一时刻只跑一个请求，续接核对完整的历史，不会串）。
func (req Request) conversation() string {
	switch {
	case req.Thread != "":
		return conversationID(req.APIKeyID, req.Thread)
	case req.Session != "":
		return conversationID(req.APIKeyID, req.Session)
	case req.ContentKey != "":
		return conversationID(req.APIKeyID, store.SessionContent+"\x00"+req.ContentKey)
	}
	return ""
}

// conversationID 是交给上游适配的对话标识（upstream.Request.Conversation）：同一个 Key 的同一个会话标识得到同一个值，
// 不带原值；没有会话标识时为空。
func conversationID(keyID int64, session string) string {
	if session == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(keyID, 10) + "\x00" + session))
	return hex.EncodeToString(sum[:16])
}
