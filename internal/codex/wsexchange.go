package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 经 WebSocket 发一个生成请求：请求体加上 "type":"response.create" 作为一个帧发出（client_metadata 里另带 WebSocket
// 才有的字段，见 wsFrame），上游的事件转成和 HTTP 一样的事件流交给执行层。连接上的内部事件不交给客户端：
// codex.rate_limits 换成额度响应头（和 HTTP 响应头同名，见 rateLimitHeaders），codex.response.metadata 里的轮次状态
// 照 HTTP 的响应头回给客户端，responsesapi.websocket_timing 丢掉。

const (
	headerLite = "X-Openai-Internal-Codex-Responses-Lite"
	// wsLimitCode 是上游拒绝在这条连接上再开请求时的错误代码（连接数或连接寿命到了）。未实抓核对。
	wsLimitCode = "websocket_connection_limit_reached"
	// wsStartKey 是 client_metadata 里每次请求的发出时间（毫秒，见 wsFrame）。
	wsStartKey = "x-codex-ws-stream-request-start-ms"
)

// sendWS 试着经 WebSocket 发。body 是改写好的请求体（见 prepareBody），帧在它的浅拷贝上拼（见 wsFrame），body 不改；
// h 是生成请求的请求头。ok 为 false 时这次没发出去（没有可用的连接、帧太大、帧没写完、上游不让在这条连接上开请求、
// 续接被拒），调用方按 body 改走 HTTP。上游验证不过历史里的加密推理时调用 repair，它改好 body、返回 true 时同样改走 HTTP。
func (a *Adapter) sendWS(ctx context.Context, hc *http.Client, acc upstream.Account, req *upstream.Request, body map[string]any, h http.Header, repair func() bool) (call *upstream.Call, ok bool, err error) {
	log := slog.With("account_id", acc.ID)
	hs := h.Clone()
	hs.Del(headerLite) // WebSocket 上写进 client_metadata（实抓）
	hs.Set("OpenAI-Beta", wsBeta)
	hs.Set("Sec-WebSocket-Extensions", wsExtensions)
	key := wsKey{account: acc.ID, conversation: req.Conversation, model: req.Model}
	search := declaresSearch(body)
	start := time.Now()
	conn, reused, why := a.ws.acquire(ctx, key, hc, handshakeDigest(hs), search, req.WebSocketWait, req.WebSocketIdle, func(dctx context.Context) (*wsConn, bool, error) {
		return a.dialWS(dctx, hc, hs, acc.ID)
	})
	if conn == nil {
		log.DebugContext(ctx, "上游 WebSocket 没有可用的连接，这次走 HTTP", "why", why)
		return nil, false, nil
	}
	// 取得连接的用时：复用时接近 0，新建时含连代理、TLS 和 WebSocket 握手（只等到 req.WebSocketWait）。
	ci := outbound.ConnInfo{Reused: reused, Wait: time.Since(start)}
	msg := wsFrame(body, req.Header, time.Now())
	next, continued, miss := conn.cont.begin(msg, req.Conversation)
	if miss != nil {
		log.InfoContext(ctx, "上游 WebSocket 没能增量续接，这次带完整历史", miss.attrs()...)
	}
	if drift := conn.cont.drift(next.others); len(drift) > 0 {
		log.InfoContext(ctx, "上游 WebSocket 这次请求的其他字段和上一次不同", "continued", continued, "fields", strings.Join(drift, "；"))
	}
	msg["type"] = "response.create"
	frame, err := marshalJSON(msg)
	if err != nil || (conn.maxMsg > 0 && int64(len(frame)) > conn.maxMsg) {
		log.DebugContext(ctx, "请求超过上游 WebSocket 的单条消息上限，这次走 HTTP", "bytes", len(frame))
		a.ws.release(conn)
		return nil, false, nil
	}
	conn.cont = next
	if !conn.opened {
		conn.opened, conn.search = true, search
	}
	if err := conn.ws.Write(ctx, websocket.MessageText, frame); err != nil {
		a.ws.discard(conn)
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		log.DebugContext(ctx, "上游 WebSocket 发送失败，这次走 HTTP", "reused", reused, "err", err)
		return nil, false, nil
	}
	ci.SentAt = time.Now()

	hdr := http.Header{}
	b := &wsBody{a: a, ctx: ctx, conn: conn, account: acc.ID, clientWS: req.ClientWebSocket, closed: make(chan struct{})}
	// 读到第一个要交给客户端的事件为止：额度、轮次状态在它之前到，连接级的错误这时还能改走 HTTP。
	for b.buf.Len() == 0 && !b.end {
		m, err := conn.next(ctx, nil)
		if err != nil {
			a.ws.discard(conn)
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			var ce websocket.CloseError
			if errors.As(err, &ce) && ce.Code == websocket.StatusMessageTooBig {
				return nil, false, nil
			}
			// 帧已经发出，上游可能已经在处理：不在这个账号上重发，交给执行层按连接失败处理。
			return nil, true, err
		}
		typ := gjson.GetBytes(m, "type").String()
		switch {
		case typ == "codex.rate_limits":
			rateLimitHeaders(m, hdr)
		case typ == "error" && gjson.GetBytes(m, "error.code").String() == wsLimitCode:
			a.ws.discard(conn)
			log.DebugContext(ctx, "上游不让在这条 WebSocket 连接上再开请求，这次走 HTTP")
			return nil, false, nil
		case typ == "error" || typ == "response.failed":
			f := a.classifyEvent(m)
			if f.Reason == encryptedRejectedCode && repair() {
				a.ws.discard(conn)
				return nil, false, nil
			}
			// 内容被拦、上下文超长和续接无关，带完整历史重发也一样被拒，照常交给执行层。
			if continued && f.Kind == upstream.KindClientError && !requestRejected(f.Reason) {
				a.ws.discard(conn)
				log.DebugContext(ctx, "上游拒绝了增量续接，这次带完整历史走 HTTP", "reason", f.Reason)
				return nil, false, nil
			}
		}
		b.handle(m, typ)
	}
	log.DebugContext(ctx, "上游 WebSocket 请求", "reused", reused, "continued", continued, "bytes", len(frame))
	call = &upstream.Call{Status: http.StatusOK, Proto: "websocket", Reused: reused, Incremental: continued, Header: hdr, Conn: ci,
		HeaderAt: time.Now(), RequestID: b.responseID, Sent: frame}
	if call.RequestID == "" {
		call.RequestID = conn.requestID
	}
	if b.turnState != "" {
		call.ClientHeader = http.Header{headerTurnState: {b.turnState}}
	}
	// 实际模型以这一轮事件里报的为准，没报时用握手时报的（连接复用时是建连那次的）。
	if call.ServedModel = b.served; call.ServedModel == "" {
		call.ServedModel = conn.served
	}
	if rerouted(call.ServedModel, req.Model) {
		if call.ClientHeader == nil {
			call.ClientHeader = http.Header{}
		}
		call.ClientHeader.Set(headerServedModel, call.ServedModel)
		// WebSocket 客户端收不到响应头：事件里报的已经照转，只在握手时报的补一个元数据事件放在最前面。
		if b.clientWS && !b.servedSent {
			rest := bytes.Clone(b.buf.Bytes())
			b.buf.Reset()
			b.buf.Write(metadataEvent(map[string]string{strings.ToLower(headerServedModel): call.ServedModel}))
			b.buf.Write(rest)
		}
	}
	if call.ModelsTag = b.modelsTag; call.ModelsTag == "" {
		call.ModelsTag = conn.modelsTag
	}
	call.Stream = upstream.NewStream(b, call.HeaderAt, a.classifyEvent)
	call.Stream.SetRewrite(clientRewrite(req.Header))
	call.Body = call.Stream
	return call, true, nil
}

// declaresSearch 判断请求是否声明了联网搜索：顶层 tools，或 input 里 additional_tools、tool_search_output 条目的 tools
// 里有 web_search（旧名字已由 prepareBody 改过来）。
func declaresSearch(body map[string]any) bool {
	has := func(tools any) bool {
		list, _ := tools.([]any)
		for _, t := range list {
			if tool, _ := t.(map[string]any); tool["type"] == "web_search" {
				return true
			}
		}
		return false
	}
	if has(body["tools"]) {
		return true
	}
	items, _ := body["input"].([]any)
	for _, it := range items {
		if item, _ := it.(map[string]any); item["type"] == "additional_tools" || item["type"] == "tool_search_output" {
			if has(item["tools"]) {
				return true
			}
		}
	}
	return false
}

// wsFrame 返回 body 的浅拷贝（client_metadata 也拷贝），在 client_metadata 里写上 WebSocket 帧才有的字段（实抓）：
// 客户端要 Responses Lite 时的 ws_request_header_x_openai_internal_codex_responses_lite，和发出时间
// x-codex-ws-stream-request-start-ms（Unix 毫秒）。之后续接（见 continuation.begin）只改拷贝的顶层字段，body 保持原样，
// 没发出去时还能照它走 HTTP。
func wsFrame(body map[string]any, client http.Header, now time.Time) map[string]any {
	msg := maps.Clone(body)
	meta, _ := body["client_metadata"].(map[string]any)
	meta = maps.Clone(meta)
	if meta == nil {
		meta = map[string]any{}
	}
	msg["client_metadata"] = meta
	if v := client.Get(headerLite); v != "" {
		meta["ws_request_header_x_openai_internal_codex_responses_lite"] = v
	}
	meta[wsStartKey] = strconv.FormatInt(now.UnixMilli(), 10)
	return msg
}

// rateLimitHeaders 把 codex.rate_limits 事件换成 HTTP 响应头里的额度（x-codex-primary-used-percent 等，见
// quotaheader.go）和点数（x-codex-credits-*、套餐额度让不让用，见 credits.go），写进 h。点数是账号的，照换；事件带了
// 单独计额度的模型（additional_rate_limits）时额度不换：分不清 rate_limits 是不是这次模型那组的（未实抓核对）。事件
// 指明了别的计量项（metered_limit_name、limit_name 不是 codex）时，额度让不让用也不换。
func rateLimitHeaders(m []byte, h http.Header) {
	if c := gjson.GetBytes(m, "credits"); c.IsObject() {
		for field, name := range map[string]string{"has_credits": "X-Codex-Credits-Has-Credits", "unlimited": "X-Codex-Credits-Unlimited"} {
			if v := c.Get(field); v.IsBool() {
				h.Set(name, strconv.FormatBool(v.Bool()))
			}
		}
		if v := c.Get("balance"); v.Type == gjson.String || v.Type == gjson.Number {
			h.Set("X-Codex-Credits-Balance", v.String())
		}
	}
	if v := gjson.GetBytes(m, "rate_limit_reached_type"); v.Type == gjson.String {
		h.Set("X-Codex-Rate-Limit-Reached-Type", v.String())
	} else if t := v.Get("type"); v.IsObject() && t.Type == gjson.String {
		h.Set("X-Codex-Rate-Limit-Reached-Type", t.String())
	}
	if extra := gjson.GetBytes(m, "additional_rate_limits"); extra.Exists() && extra.Type != gjson.Null &&
		!((extra.IsArray() || extra.IsObject()) && len(extra.Raw) <= 2) {
		return
	}
	named := false
	for _, key := range []string{"metered_limit_name", "limit_name"} {
		if v := strings.TrimSpace(gjson.GetBytes(m, key).String()); v != "" && !strings.EqualFold(v, "codex") {
			named = true
		}
	}
	for field, name := range map[string]string{"allowed": "X-Codex-Allowed", "limit_reached": "X-Codex-Limit-Reached"} {
		if v := gjson.GetBytes(m, "rate_limits."+field); v.IsBool() && !named {
			h.Set(name, strconv.FormatBool(v.Bool()))
		}
	}
	for _, name := range []string{"primary", "secondary"} {
		w := gjson.GetBytes(m, "rate_limits."+name)
		if !w.IsObject() {
			continue
		}
		prefix := "X-Codex-" + name + "-"
		for field, suffix := range map[string]string{"used_percent": "used-percent", "window_minutes": "window-minutes",
			"reset_at": "reset-at"} {
			if v := w.Get(field); v.Type == gjson.Number {
				h.Set(prefix+suffix, v.Raw)
			}
		}
	}
}

// wsBody 把一个请求在连接上收到的事件转成 SSE，交给 upstream.Stream 读。收到结束事件（response.completed、
// response.incomplete）后连接放回池里；出错、中途关闭时断开连接。Read 和 Close 可以在不同的协程里调用。
type wsBody struct {
	a       *Adapter
	ctx     context.Context
	conn    *wsConn
	account int64
	// clientWS 为 true 时客户端也是 WebSocket：codex.response.metadata（轮次状态）照转，响应头回不给它。
	clientWS   bool
	buf        bytes.Buffer
	end        bool
	turnState  string
	modelsTag  string // 这一轮 codex.response.metadata 里的模型目录版本标记
	served     string // 这一轮事件里上游报的实际模型（见 eventModel）
	servedSent bool   // served 所在的事件会交给客户端
	responseID string
	closed     chan struct{}
	closeOnce  sync.Once
	finishOnce sync.Once
}

func (b *wsBody) Read(p []byte) (int, error) {
	for b.buf.Len() == 0 {
		if b.end {
			return 0, io.EOF
		}
		m, err := b.conn.next(b.ctx, b.closed)
		if err != nil {
			b.end = true
			b.finish(false)
			return 0, err
		}
		b.handle(m, gjson.GetBytes(m, "type").String())
	}
	return b.buf.Read(p)
}

func (b *wsBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	b.finish(false)
	return nil
}

// finish 在请求结束时归还（ok）或断开连接，只做一次。
func (b *wsBody) finish(ok bool) {
	b.finishOnce.Do(func() {
		if ok {
			b.a.ws.release(b.conn)
		} else {
			b.a.ws.discard(b.conn)
		}
	})
}

// handle 处理一条消息：记续接状态，内部事件拿走，其余编码成 SSE；结束事件归还连接，错误事件断开连接。
func (b *wsBody) handle(m []byte, typ string) {
	b.conn.cont.observe(typ, m)
	if v := eventModel(m); v != "" {
		b.served = v
		switch {
		case typ == "codex.response.metadata":
			b.servedSent = b.clientWS
		case strings.HasPrefix(typ, "codex."), typ == "responsesapi.websocket_timing":
			b.servedSent = false
		default:
			b.servedSent = true
		}
	}
	switch {
	case typ == "codex.response.metadata":
		if ts := gjson.GetBytes(m, "headers.x-codex-turn-state").String(); ts != "" {
			b.a.turns.note(ts, b.account, b.a.clock())
			if b.turnState == "" {
				b.turnState = ts
			}
		}
		if t := modelsTag(gjson.GetBytes(m, "headers.x-models-etag").String()); t != "" {
			b.modelsTag = t
		}
		if b.clientWS {
			writeEvent(&b.buf, typ, m)
		}
	case strings.HasPrefix(typ, "codex."), typ == "responsesapi.websocket_timing":
	default:
		if typ == "response.created" {
			b.responseID = gjson.GetBytes(m, "response.id").String()
		}
		writeEvent(&b.buf, typ, m)
	}
	switch typ {
	case "response.completed", "response.incomplete":
		b.end = true
		b.finish(true)
	case "error", "response.failed":
		b.end = true
		b.finish(false)
	}
}

// writeEvent 把一条消息编码成 SSE 事件：event 行是事件类型，data 是单行 JSON。
func writeEvent(w *bytes.Buffer, typ string, data []byte) {
	if bytes.ContainsAny(data, "\r\n") {
		var c bytes.Buffer
		if json.Compact(&c, data) == nil {
			data = c.Bytes()
		}
	}
	if typ != "" && !strings.ContainsAny(typ, "\r\n") {
		w.WriteString("event: ")
		w.WriteString(typ)
		w.WriteByte('\n')
	}
	w.WriteString("data: ")
	w.Write(data)
	w.WriteString("\n\n")
}
