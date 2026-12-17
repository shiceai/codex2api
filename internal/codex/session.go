package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// 客户端的会话信息：转发 Codex 协议的请求头，会话类标识按账号映射，上游签发的轮次状态只转给签发它的账号。

// forwardNames 是按名字转发给上游的客户端请求头（规范写法）。x-codex- 开头的另外整类转发（见 forwardHeaders）；
// x-openai-、x-oai- 开头的只转这里列的：设备证明、账号路由、地域、托管认证都在这两类里，不能由客户端带给上游。
// 名单取自官方 Codex CLI 0.175.0 的程序：会话、线程、请求 ID 和 Responses Lite 实抓见过（2026-12-09），
// 子代理（x-openai-subagent）、记忆生成（x-openai-memgen-request）、计时（x-responsesapi-include-timing-metrics）
// 未实抓核对。
var forwardNames = map[string]bool{
	"Session-Id":                             true,
	"Thread-Id":                              true,
	"X-Client-Request-Id":                    true,
	"X-Openai-Internal-Codex-Responses-Lite": true,
	"X-Openai-Subagent":                      true,
	"X-Openai-Memgen-Request":                true,
	"X-Responsesapi-Include-Timing-Metrics":  true,
}

// 适配自己按账号生成的 x-codex- 请求头，客户端带的不转。
const (
	headerInstallationID = "X-Codex-Installation-Id"
	headerRoutingHint    = "X-Codex-Routing-Hint"
	headerTurnState      = "X-Codex-Turn-State"
	headerTurnMetadata   = "X-Codex-Turn-Metadata"
)

// turnMetadataWorkspaces 是 turn metadata 里工作区 Git 信息的字段（见 scopeTurnMetadata）。
const turnMetadataWorkspaces = "workspaces"

// 会话类标识所在的字段（请求头、client_metadata、turn metadata 里同名）。轮次 ID（turn_id、root_turn_id、
// parent_turn_id）不在里面：它们只标识一次提问，保留客户端的原值。
var (
	idFields = map[string]bool{
		"session_id": true, "thread_id": true, "context_window_id": true, "parent_thread_id": true,
		"forked_from_thread_id": true, "conversation_id": true, "guardian_classifier_source_thread_id": true,
		"x-client-request-id": true, "x-codex-parent-thread-id": true, "parentThreadId": true,
		"Session-Id": true, "Thread-Id": true, "X-Client-Request-Id": true, "X-Codex-Parent-Thread-Id": true,
	}
	windowFields       = map[string]bool{"window_id": true, "x-codex-window-id": true, "codexWindowId": true, "X-Codex-Window-Id": true}
	installationFields = map[string]bool{"installation_id": true, "installationId": true, "x-codex-installation-id": true}
)

// forwardHeaders 把客户端请求头 src 里 Codex 协议的部分写进发给上游的 dst：forwardNames 里的和 x-codex- 开头的
// （适配自己生成的安装身份、路由提示除外）。会话类标识按账号映射（inst 是账号的安装身份），turn metadata 里的同样处理
// （stripGit 时去掉工作区 Git 信息，见 scopeTurnMetadata）；客户端带回来的轮次状态是别的账号签发的就不转（见 turnStates）。
func (a *Adapter) forwardHeaders(dst, src http.Header, inst string, accountID int64, stripGit bool) {
	for k, vs := range src {
		if len(vs) == 0 || !(forwardNames[k] || strings.HasPrefix(k, "X-Codex-")) {
			continue
		}
		v := vs[0]
		switch {
		case k == headerInstallationID, k == headerRoutingHint:
			continue
		case k == headerTurnState:
			if owner, ok := a.turns.owner(v, a.clock()); ok && owner != accountID {
				continue
			}
		case k == headerTurnMetadata:
			v = scopeTurnMetadata(inst, v, stripGit)
		default:
			if m, ok := scopeValue(inst, k, v); ok {
				v = m
			}
		}
		dst.Set(k, v)
	}
	// 官方 CLI 写作 Session-Id，也认 session_id 的写法（规范化后是 Session_id）。
	if dst.Get("Session-Id") == "" {
		if v := src.Get("session_id"); v != "" {
			dst.Set("Session-Id", scopedID(inst, v))
		}
	}
}

// scopeValue 按字段名映射一个会话类标识（见 idFields、windowFields），安装身份换成账号的；不是这些字段或值为空时
// ok 为 false。
func scopeValue(inst, field, v string) (string, bool) {
	switch {
	case v == "":
		return "", false
	case idFields[field]:
		return scopedID(inst, v), true
	case windowFields[field]:
		return scopedWindowID(inst, v), true
	case installationFields[field]:
		return inst, true
	}
	return "", false
}

// scopeClientMetadata 映射请求体 client_metadata 里的会话类标识和 turn metadata（stripGit 见 scopeTurnMetadata），
// 写上账号的安装身份。
func scopeClientMetadata(meta map[string]any, inst string, stripGit bool) {
	for k, v := range meta {
		s, ok := v.(string)
		if !ok {
			continue
		}
		if k == "x-codex-turn-metadata" {
			meta[k] = scopeTurnMetadata(inst, s, stripGit)
		} else if m, ok := scopeValue(inst, k, s); ok {
			meta[k] = m
		}
	}
	meta["x-codex-installation-id"] = inst
}

// scopeTurnMetadata 映射 turn metadata（JSON 对象的字符串）里的会话类标识、换上账号的安装身份，其余字段、顺序和写法
// 不变；不是 JSON 对象时原样返回。stripGit 时去掉工作区（workspaces：Git 仓库根目录 → 远端地址、最新提交、有没有改动）：
// 官方 CLI 只给 Git 仓库记工作区，不在仓库里时没有这个字段（源码 non_empty_workspaces），去掉后和那时一样。
func scopeTurnMetadata(inst, raw string, stripGit bool) string {
	if !gjson.Valid(raw) {
		return raw
	}
	obj := gjson.Parse(raw)
	if !obj.IsObject() {
		return raw
	}
	var b strings.Builder
	b.WriteByte('{')
	obj.ForEach(func(k, v gjson.Result) bool {
		if stripGit && k.String() == turnMetadataWorkspaces {
			return true
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(k.Raw)
		b.WriteByte(':')
		if m, ok := scopeValue(inst, k.String(), v.Str); ok && v.Type == gjson.String {
			s, _ := json.Marshal(m)
			b.Write(s)
		} else {
			b.WriteString(v.Raw)
		}
		return true
	})
	b.WriteByte('}')
	return b.String()
}

// scopedCacheKey 映射 prompt_cache_key：整个值按 scopedID 映射；自动审核的缓存键（guardian:、guardian-v2: 加线程 ID）
// 保留前缀、只映射线程 ID，和线程 ID 的映射结果一致。
func scopedCacheKey(inst, key string) string {
	for _, p := range []string{"guardian:", "guardian-v2:"} {
		if rest, ok := strings.CutPrefix(key, p); ok {
			if _, isUUID := parseUUID(rest); isUUID {
				return p + scopedID(inst, rest)
			}
		}
	}
	return scopedID(inst, key)
}

// scopedID 把客户端的会话类标识换成这个账号专用的值：同一账号（安装身份）、同一原值总是得到同一个结果，上游的缓存照常
// 命中；不同账号的结果不同，号池里的账号不会因为同一个会话 ID 被关联起来。结果是 UUID 的样子：原值是 UUIDv7（官方 CLI
// 的会话、线程 ID）时保留它的毫秒时间戳、版本仍是 7，其余按 UUIDv4 的样子，不补造时间。
// 派生规则（含前缀串）不能改：改了所有会话在上游的缓存键都会变。
func scopedID(inst, original string) string {
	sum := sha256.Sum256([]byte("codex-account-correlation-v1\x00" + inst + "\x00" + original))
	var b [16]byte
	copy(b[:], sum[:16])
	if u, ok := parseUUID(original); ok && u[6]>>4 == 7 && u[8]&0xc0 == 0x80 {
		copy(b[:6], u[:6])
		b[6] = b[6]&0x0f | 0x70
	} else {
		b[6] = b[6]&0x0f | 0x40
	}
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

// scopedWindowID 映射窗口 ID：官方的写法是"线程 ID:窗口序号"，线程 ID 照 scopedID 映射、序号保留；别的写法整体映射。
func scopedWindowID(inst, v string) string {
	if thread, n, ok := strings.Cut(v, ":"); ok && n != "" && strings.Trim(n, "0123456789") == "" {
		if _, isUUID := parseUUID(thread); isUUID {
			return scopedID(inst, thread) + ":" + n
		}
	}
	return scopedID(inst, v)
}

// parseUUID 解析 8-4-4-4-12 写法的 UUID（大小写都认）。
func parseUUID(s string) ([16]byte, bool) {
	var u [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, false
	}
	h := s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36]
	if _, err := hex.Decode(u[:], []byte(h)); err != nil {
		return u, false
	}
	return u, true
}

func formatUUID(b [16]byte) string {
	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" + hex.EncodeToString(b[6:8]) + "-" +
		hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:16])
}

// 轮次状态的记录上限：闲置超过 turnStateTTL 的忘掉，最多记 turnStateLimit 个。
const (
	turnStateTTL   = 6 * time.Hour
	turnStateLimit = 20_000
)

// turnStates 记上游签发的轮次状态（响应头 x-codex-turn-state）是哪个账号的。上游按账号签发，客户端在同一轮的下一个
// 请求里带回来（让上游把这一轮路由到同一处）；这一轮中途换了账号时不能转给新账号。只记摘要，可并发使用，零值可用；
// 忘掉或网关重启后不知道归属的照常转发。
type turnStates struct {
	mu sync.Mutex
	m  map[[32]byte]turnOwner
}

type turnOwner struct {
	account int64
	used    time.Time
}

// note 记下 account 签发了 state。满了先清过期的，还满就随机清掉十分之一。
func (t *turnStates) note(state string, account int64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[[32]byte]turnOwner{}
	}
	if len(t.m) >= turnStateLimit {
		for k, o := range t.m {
			if now.Sub(o.used) > turnStateTTL {
				delete(t.m, k)
			}
		}
		for k := range t.m {
			if len(t.m) < turnStateLimit*9/10 {
				break
			}
			delete(t.m, k)
		}
	}
	t.m[sha256.Sum256([]byte(state))] = turnOwner{account: account, used: now}
}

// owner 返回签发 state 的账号；没记过或已过期时 ok 为 false。
func (t *turnStates) owner(state string, now time.Time) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := sha256.Sum256([]byte(state))
	o, ok := t.m[k]
	if !ok {
		return 0, false
	}
	if now.Sub(o.used) > turnStateTTL {
		delete(t.m, k)
		return 0, false
	}
	o.used = now
	t.m[k] = o
	return o.account, true
}
