package codex

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/shiceai/codex2api/internal/outbound"
)

// 上游 WebSocket 的连接池。官方 CLI 默认经 WebSocket 发生成请求（实抓，2026-12-09）：GET 生成地址升级成 WebSocket，
// 握手带 OpenAI-Beta: responses_websockets=2026-02-06，之后每个请求发一个 response.create 帧，上游的事件一条消息一个。
//
// 连接按账号、对话、模型复用，一条连接同时只跑一个请求。连接在用、正在建连、出口熔断时这次走 HTTP；没有连接时建连，
// 在调度设置的建连等待（upstream.Request.WebSocketWait）内连上就用，连不上这么快的这次走 HTTP、连接建好后留给下一次。
// 官方 CLI 在会话开始时就建连（实抓），网关要等对话的第一个请求到了才能建。闲置 wsIdleTimeout 或用了 wsMaxAge 的连接
// 关掉。上游不按闲置时长断开：真号实测（2026-12-14）闲置 6、12、24、40 分钟的连接都还能复用，期间上游只偶尔正常关闭
// 一条（读协程发现后移出池，下次建新的）；所以闲置时限按用户两轮之间的停顿定，留在寿命上限之内。
//
// 上游只认连接第一帧（预热也算）声明的联网搜索：第一帧没声明的连接，后面的帧再声明（顶层 tools 或 additional_tools
// 条目里），上游不回事件、直接正常关闭连接（真号实测，2026-12-13；后加函数工具、生图工具不受影响）。所以这次要搜索、
// 而连接第一帧没声明时换一条新连接，新连接第一帧带着搜索，之后这个对话搜不搜都能复用。

const (
	wsBeta = "responses_websockets=2026-02-06"
	// wsExtensions 是握手带的压缩扩展，照官方 CLI 的写法（实抓）。上游接受时回 permessage-deflate（不带参数），它发的
	// 消息压缩、沿用上文（每条连接记 32 KB 的上文来解压）；我们发的帧不压缩：实抓里扩展没谈成，CLI 的帧没压缩，
	// 谈成后 CLI 压不压未实抓核对，压缩的一端每条连接要常驻几百 KB。上游回了别的参数时握手失败，这次走 HTTP。
	wsExtensions = "permessage-deflate; client_max_window_bits"

	wsIdleTimeout = 30 * time.Minute
	wsMaxAge      = 55 * time.Minute
	// wsIdlePerAccount 是调度设置没给（upstream.Request.WebSocketIdle 为 0）时每个账号最多留的空闲连接数。
	wsIdlePerAccount = 16
	wsDialTimeout    = 30 * time.Second
	// wsReadLimit 是上游没给单条消息上限（x-codex-websocket-max-message-bytes，实抓是 128 MiB）时读消息的上限。
	wsReadLimit = 128 << 20
	// wsQueue 是连接上读到、还没交出的消息数上限，读得慢时不再从连接读。
	wsQueue = 64

	// 出口熔断：同一出口 wsBreakerWindow 内建连失败 wsBreakerFailures 次（连不上、5xx、协议错误），之后 wsBreakerOpen
	// 内这个出口的请求都走 HTTP。上游回了 4xx 的不算（出口是通的，是账号或请求的问题）。
	wsBreakerFailures = 3
	wsBreakerWindow   = 30 * time.Second
	wsBreakerOpen     = 30 * time.Second
)

// perRequestHeaders 是握手头里每个请求各不相同的部分，不算进连接的建连条件：复用连接时这些值以第一个请求的为准，
// 后面的请求在 client_metadata 里另带（请求 ID、轮次元数据、窗口 ID 官方 CLI 都写在请求体里）；轮次状态只在建连时带
// （实抓：同一条连接上的后续请求不再带）。
var perRequestHeaders = map[string]bool{
	"Cookie": true, "X-Client-Request-Id": true, headerTurnMetadata: true, headerTurnState: true, "X-Codex-Window-Id": true,
}

// handshakeDigest 是握手头里决定连接能不能复用的部分（令牌、身份、会话、模型路由等）的摘要。
func handshakeDigest(h http.Header) [32]byte {
	keys := make([]string, 0, len(h))
	for k := range h {
		if !perRequestHeaders[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	s := sha256.New()
	for _, k := range keys {
		s.Write([]byte(k))
		s.Write([]byte{0})
		s.Write([]byte(strings.Join(h[k], "\x01")))
		s.Write([]byte{0})
	}
	var out [32]byte
	s.Sum(out[:0])
	return out
}

type wsKey struct {
	account      int64
	conversation string
	model        string
}

// wsConn 是一条上游 WebSocket 连接。读协程（pump）一直读，回应 ping、发现断开；读到的消息交给持有连接的请求。
type wsConn struct {
	key       wsKey
	ws        *websocket.Conn
	hc        *http.Client
	fp        [32]byte
	created   time.Time
	maxMsg    int64  // 上游给的单条消息上限，0 是没给
	requestID string // 握手响应的 x-oai-request-id
	modelsTag string // 握手响应的模型目录版本标记（见 headerModelsTag）
	served    string // 握手响应报的实际模型（见 headerServedModel），没报时为空

	msgs     chan []byte
	done     chan struct{} // 读协程退出时关闭，之后 err 可读
	err      error
	stop     chan struct{}
	stopOnce sync.Once

	// busy、idle、idleSince（开始闲置的时间）由 wsPool.mu 保护。
	busy      bool
	idle      *time.Timer
	idleSince time.Time
	// opened 表示连接上发过帧，search 表示第一帧声明了联网搜索（见 declaresSearch）。由持有连接的一方写，
	// 连接空闲时在 wsPool.mu 下读。
	opened, search bool
	// cont 只由持有连接的一方读写。
	cont continuation
}

var errWSClosed = errors.New("websocket connection closed")

func (c *wsConn) pump(onExit func(*wsConn)) {
	defer func() {
		close(c.done)
		onExit(c)
	}()
	for {
		typ, data, err := c.ws.Read(context.Background())
		if err != nil {
			c.err = err
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		select {
		case c.msgs <- data:
		case <-c.stop:
			c.err = errWSClosed
			return
		}
	}
}

func (c *wsConn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// next 取下一条消息：连接断开时先交完已读到的，再返回断开的原因；ctx 取消或 cancel 关闭时提前返回。
func (c *wsConn) next(ctx context.Context, cancel <-chan struct{}) ([]byte, error) {
	select {
	case m := <-c.msgs:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-cancel:
		return nil, errWSClosed
	case <-c.done:
		select {
		case m := <-c.msgs:
			return m, nil
		default:
		}
		return nil, fmt.Errorf("codex: upstream websocket closed: %w", c.err)
	}
}

// kill 立即断开，不等关闭握手（请求中途放弃、出错时）。
func (c *wsConn) kill() {
	c.stopOnce.Do(func() {
		close(c.stop)
		_ = c.ws.CloseNow()
	})
}

// shut 正常关闭（闲置、到期时），关闭握手在后台等。
func (c *wsConn) shut() {
	c.stopOnce.Do(func() {
		close(c.stop)
		go func() { _ = c.ws.Close(websocket.StatusNormalClosure, "") }()
	})
}

// wsPool 是连接池，零值可用，可并发使用。
type wsPool struct {
	mu       sync.Mutex
	conns    map[wsKey]*wsConn
	dialing  map[wsKey]bool
	breakers map[*http.Client]*wsBreaker
	// idleMax 是每个账号最多留的空闲连接数，超出时关掉闲置最久的：没有会话标识的客户端按对话开头的内容认对话，一次性的
	// 请求多时，每个都会留下一条只用过一次的连接。取最近一个请求带的设置，0 时按 wsIdlePerAccount。
	idleMax int
}

// wsDialer 建一条连接；origin 为 true 表示失败算出口的（连不上、5xx、协议错误），计入熔断。
type wsDialer func(ctx context.Context) (c *wsConn, origin bool, err error)

// acquire 取 key 的连接，取到时连接归调用方独占，用完调 release 或 discard。reused 表示连接之前用过（可以续接）。
// 没有连接时建连，最多等 wait，等不到的连接建好后留在池里。search 表示这次声明了联网搜索：已有的连接第一帧没声明时
// 换一条（见包说明）。idle 是每个账号最多留的空闲连接数（见 wsPool.idleMax）。返回 nil 时这次走 HTTP，why 是原因。
func (p *wsPool) acquire(ctx context.Context, key wsKey, hc *http.Client, fp [32]byte, search bool, wait time.Duration, idle int, dial wsDialer) (conn *wsConn, reused bool, why string) {
	now := time.Now()
	p.mu.Lock()
	p.idleMax = idle
	if p.conns == nil {
		p.conns, p.dialing, p.breakers = map[wsKey]*wsConn{}, map[wsKey]bool{}, map[*http.Client]*wsBreaker{}
	}
	if c := p.conns[key]; c != nil {
		switch {
		case c.busy:
			p.mu.Unlock()
			return nil, false, "busy"
		case c.closed() || c.hc != hc || c.fp != fp || now.Sub(c.created) > wsMaxAge || (search && c.opened && !c.search):
			p.removeLocked(c)
			c.shut()
		default:
			p.takeLocked(c)
			p.mu.Unlock()
			return c, true, ""
		}
	}
	if p.dialing[key] {
		p.mu.Unlock()
		return nil, false, "dialing"
	}
	if b := p.breakers[hc]; b != nil && !b.allow(now) {
		p.mu.Unlock()
		return nil, false, "breaker open"
	}
	p.dialing[key] = true
	p.mu.Unlock()

	ready := make(chan error, 1)
	go func() {
		dctx, cancel := context.WithTimeout(context.Background(), wsDialTimeout)
		defer cancel()
		c, origin, err := dial(dctx)
		p.mu.Lock()
		delete(p.dialing, key)
		p.noteDialLocked(hc, err == nil || !origin, time.Now())
		if err == nil {
			c.key, c.hc, c.fp = key, hc, fp
			p.conns[key] = c
			p.armLocked(c)
			p.trimLocked(key.account)
			go c.pump(p.dropClosed)
		}
		p.mu.Unlock()
		ready <- err
	}()
	if wait <= 0 {
		return nil, false, "not waiting"
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case err := <-ready:
		if err != nil {
			return nil, false, "dial failed: " + err.Error()
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if c := p.conns[key]; c != nil && !c.busy && !c.closed() {
			p.takeLocked(c)
			return c, false, ""
		}
		return nil, false, "taken"
	case <-t.C:
		return nil, false, "slow dial"
	case <-ctx.Done():
		return nil, false, "canceled"
	}
}

func (p *wsPool) takeLocked(c *wsConn) {
	c.busy = true
	if c.idle != nil {
		c.idle.Stop()
	}
}

// armLocked 让空闲的连接 wsIdleTimeout 后关掉。
func (p *wsPool) armLocked(c *wsConn) {
	c.busy = false
	c.idleSince = time.Now()
	if c.idle == nil {
		c.idle = time.AfterFunc(wsIdleTimeout, func() { p.expire(c) })
	} else {
		c.idle.Reset(wsIdleTimeout)
	}
}

func (p *wsPool) removeLocked(c *wsConn) {
	if p.conns[c.key] == c {
		delete(p.conns, c.key)
	}
	if c.idle != nil {
		c.idle.Stop()
	}
}

// release 把用完的连接放回池里；连接已断开、到期或被替换时关掉。
func (p *wsPool) release(c *wsConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[c.key] != c || c.closed() || time.Since(c.created) > wsMaxAge {
		p.removeLocked(c)
		c.shut()
		return
	}
	p.armLocked(c)
	p.trimLocked(c.key.account)
}

// trimLocked 让账号的空闲连接不超过 idleMax，多出的关掉闲置最久的。
func (p *wsPool) trimLocked(account int64) {
	limit := p.idleMax
	if limit <= 0 {
		limit = wsIdlePerAccount
	}
	var idle []*wsConn
	for _, c := range p.conns {
		if c.key.account == account && !c.busy {
			idle = append(idle, c)
		}
	}
	if len(idle) <= limit {
		return
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].idleSince.Before(idle[j].idleSince) })
	for _, c := range idle[:len(idle)-limit] {
		p.removeLocked(c)
		c.shut()
	}
}

// discard 断开连接并移出池（请求中途放弃、出错时）。
func (p *wsPool) discard(c *wsConn) {
	p.mu.Lock()
	p.removeLocked(c)
	p.mu.Unlock()
	c.kill()
}

// expire 关掉闲置到期的连接；期间又被取走的不动。
func (p *wsPool) expire(c *wsConn) {
	p.mu.Lock()
	if c.busy || p.conns[c.key] != c {
		p.mu.Unlock()
		return
	}
	p.removeLocked(c)
	p.mu.Unlock()
	c.shut()
}

// dropClosed 是读协程退出时的回调：空闲的连接移出池，在用的由持有方处理。上游断开的（不是我们关的）记一条调试日志。
func (p *wsPool) dropClosed(c *wsConn) {
	p.mu.Lock()
	busy, idle := c.busy, time.Since(c.idleSince)
	if !busy {
		p.removeLocked(c)
	}
	p.mu.Unlock()
	select {
	case <-c.stop:
	default:
		if busy {
			idle = 0
		}
		slog.Debug("上游断开了 WebSocket 连接", "account_id", c.key.account, "busy", busy, "idle", idle.Round(time.Second).String(),
			"age", time.Since(c.created).Round(time.Second).String(), "status", int(websocket.CloseStatus(c.err)))
	}
	c.kill()
}

func (p *wsPool) noteDialLocked(hc *http.Client, ok bool, now time.Time) {
	b := p.breakers[hc]
	if ok {
		if b != nil && b.allow(now) {
			delete(p.breakers, hc)
		}
		return
	}
	if b == nil {
		b = &wsBreaker{}
		p.breakers[hc] = b
	}
	b.fail(now)
}

// wsBreaker 是一个出口的建连熔断。
type wsBreaker struct {
	fails     []time.Time
	openUntil time.Time
}

func (b *wsBreaker) allow(now time.Time) bool { return !now.Before(b.openUntil) }

func (b *wsBreaker) fail(now time.Time) {
	keep := b.fails[:0]
	for _, t := range b.fails {
		if now.Sub(t) < wsBreakerWindow {
			keep = append(keep, t)
		}
	}
	b.fails = append(keep, now)
	if len(b.fails) >= wsBreakerFailures {
		b.openUntil = now.Add(wsBreakerOpen)
		b.fails = b.fails[:0]
	}
}

// dialWS 建一条连接：握手头是 h，经账号出口的 hc 连（HTTP/1.1 升级）。握手响应发的 Cookie 记到账号上。
func (a *Adapter) dialWS(ctx context.Context, hc *http.Client, h http.Header, accountID int64) (*wsConn, bool, error) {
	start := time.Now()
	dc := *hc
	dc.Transport = offerTransport{base: hc.Transport}
	ws, resp, err := websocket.Dial(outbound.WithHeaderOrder(ctx, wsHeaderNames(h)), a.backendURL(responsesPath), &websocket.DialOptions{HTTPClient: &dc, HTTPHeader: h,
		CompressionMode: websocket.CompressionContextTakeover, CompressionThreshold: math.MaxInt32})
	status := 0
	if resp != nil {
		status = resp.StatusCode
		a.cookies.note(accountID, resp.Header, a.clock())
	}
	if err != nil {
		ext := ""
		if resp != nil {
			ext = resp.Header.Get("Sec-WebSocket-Extensions")
		}
		slog.Debug("上游 WebSocket 建连失败", "account_id", accountID, "status", status, "ext", ext, "ms", time.Since(start).Milliseconds(), "err", err)
		origin := resp == nil || status == http.StatusSwitchingProtocols || status >= 500
		return nil, origin, err
	}
	slog.Debug("上游 WebSocket 已连上", "account_id", accountID, "ms", time.Since(start).Milliseconds())
	maxMsg, _ := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-Codex-Websocket-Max-Message-Bytes")), 10, 64)
	maxMsg = max(maxMsg, 0)
	limit := maxMsg
	if limit == 0 {
		limit = wsReadLimit
	}
	ws.SetReadLimit(limit)
	return &wsConn{ws: ws, created: time.Now(), maxMsg: maxMsg, requestID: requestID(resp.Header),
		modelsTag: modelsTag(resp.Header.Get(headerModelsTag)), served: strings.TrimSpace(resp.Header.Get(headerServedModel)),
		msgs: make(chan []byte, wsQueue), done: make(chan struct{}), stop: make(chan struct{})}, false, nil
}

// wsHeaderOrder 是 WebSocket 握手请求的请求头顺序和写法（实抓）：前五个由 WebSocket 库写、首字母大写，其余全小写。
var wsHeaderOrder = []string{"Host", "Connection", "Upgrade", "Sec-WebSocket-Version", "Sec-WebSocket-Key",
	"cookie", "chatgpt-account-id", "authorization", "user-agent", "originator", "version",
	"x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features", "x-client-request-id",
	"session-id", "thread-id", "x-codex-window-id", "x-codex-turn-metadata", "x-codex-routing-hint",
	"openai-beta", "x-codex-installation-id"}

// wsHeaderNames 返回握手请求的完整写出顺序：wsHeaderOrder，再是 h 里其余转发的头（小写、按名字排；未实抓核对），
// 最后是库写的 sec-websocket-extensions（实抓在最后）。经出口时按它写（见 outbound.WithHeaderOrder）。
func wsHeaderNames(h http.Header) []string {
	placed := map[string]bool{"sec-websocket-extensions": true}
	names := make([]string, 0, len(wsHeaderOrder)+len(h)+1)
	for _, name := range wsHeaderOrder {
		placed[strings.ToLower(name)] = true
		names = append(names, name)
	}
	var extra []string
	for k := range h {
		if lc := strings.ToLower(k); !placed[lc] {
			placed[lc] = true
			extra = append(extra, lc)
		}
	}
	sort.Strings(extra)
	return append(append(names, extra...), "sec-websocket-extensions")
}

// offerTransport 把握手请求的压缩扩展换回官方 CLI 的写法（库只会写 permessage-deflate）。
type offerTransport struct{ base http.RoundTripper }

func (t offerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if r.Header.Get("Sec-WebSocket-Extensions") != wsExtensions {
		r = r.Clone(r.Context())
		r.Header.Set("Sec-WebSocket-Extensions", wsExtensions)
	}
	return base.RoundTrip(r)
}
