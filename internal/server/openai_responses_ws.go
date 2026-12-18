package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
	"github.com/shiceai/codex2api/internal/convert/videoread"
	"github.com/shiceai/codex2api/internal/logx"
	"github.com/shiceai/codex2api/internal/openai"
	"github.com/shiceai/codex2api/internal/relay"
)

// OpenAI Responses 的 WebSocket 入站：GET /v1/responses 升级成 WebSocket。官方 Codex CLI 开了 supports_websockets
// 时这样连（OpenAI Responses 的 WebSocket 模式）：客户端每发一条 {"type":"response.create", ...请求体}，网关当作一个
// 流式的 Responses 请求处理（检查、选号、重试、用量都和 POST 一样），事件一条消息一个发回。一条连接上的请求逐个处理，
// 前一个没完时收到的先排队。出错时发 {"type":"error","status":...} 事件，连接不断。
//
// 增量续接：客户端在同一条连接上用 previous_response_id 指上一个响应、只发新增的输入。上一个响应只在上游的某一条
// 连接里（store=false），换号、改走 HTTP 时上游认不出，所以网关记着这条连接上一个请求的完整输入和上游的输出，下一个
// 请求指的正是它时拼回完整对话、去掉 previous_response_id，之后和 HTTP 客户端发来的完整对话一样处理（上游适配能续接时
// 再压回增量）。记的对话只在内存里：连接空闲 wsInIdle 后断开、释放；所有连接合计超过 wsInHistoryCap 时先断开空闲最久的。
// 客户端重连后在新连接上发完整对话。

const (
	// wsInQueue 是前一个请求没完时最多排队的消息数，再多就断开（客户端应该一次只发一个请求）。
	wsInQueue = 8
	// wsInPing 是给客户端发 ping 的间隔：反代会断开太久没数据的连接（nginx 默认 60 秒）。wsInPong 是等回应的时间。
	wsInPing = 30 * time.Second
	wsInPong = 15 * time.Second
	// headerWSMaxMessage 是握手响应里告诉客户端单条消息上限的响应头（Codex 客户端读它，Codex 上游也给）。
	headerWSMaxMessage = "X-Codex-Websocket-Max-Message-Bytes"
	// headerTurnState 是 Codex 客户端的轮次状态。WebSocket 上它只在握手时带（属于建连时正在进行的那一轮），
	// 只交给这条连接的第一个请求，之后的轮次不再带旧值。
	headerTurnState = "X-Codex-Turn-State"
)

const (
	// wsInIdle 是连接空闲多久后断开（释放记着的对话）：和上游连接的闲置时间一样，过后上游那边也续接不了了。
	wsInIdle = 5 * time.Minute
	// wsInHistoryCap 是所有连接记着的对话合计的上限。
	wsInHistoryCap = 256 << 20
)

// wsHub 管着所有入站 WebSocket 连接：记着的对话的合计大小、关服务时的收尾。零值可用。
type wsHub struct {
	mu      sync.Mutex
	clients map[*wsClient]struct{}
	total   int64
	closing bool
	drain   chan struct{} // 关服务时关闭
	wg      sync.WaitGroup
	// idle、limit 是空闲断开的时间和记着的对话合计的上限，零值时用 wsInIdle、wsInHistoryCap（测试里改小）。
	idle  time.Duration
	limit int64
}

func (h *wsHub) idleTimeout() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idle > 0 {
		return h.idle
	}
	return wsInIdle
}

// wsClient 是一条入站 WebSocket 连接。
type wsClient struct {
	hub  *wsHub
	conn *websocket.Conn
	// key 是握手时的 API Key 明文，每个请求重新查一次（连接期间 Key 可能被停用、删除或到期）。
	key string
	// busy、idleAt、size、evicted 由 wsHub.mu 保护：在处理请求、上次请求结束的时间、记着的对话的字节数，
	// 被要求断开（释放内存）时关闭的 evicted。
	busy    bool
	idleAt  time.Time
	size    int64
	evicted chan struct{}
	// last 是上一个完成的响应，只在处理请求的协程里用。
	last *wsLast
}

// wsLast 是连接上一个完成的响应：ID、请求的完整输入和上游的输出（原样的 JSON 条目）。
type wsLast struct {
	id     string
	input  []json.RawMessage
	output []json.RawMessage
}

func (h *wsHub) drainCh() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.drain == nil {
		h.drain = make(chan struct{})
	}
	return h.drain
}

// join 登记一条连接，关服务时返回 false。
func (h *wsHub) join(c *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	if h.clients == nil {
		h.clients = map[*wsClient]struct{}{}
	}
	h.clients[c] = struct{}{}
	h.wg.Add(1)
	return true
}

func (h *wsHub) leave(c *wsClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.total -= c.size
	c.size = 0
	h.mu.Unlock()
	h.wg.Done()
}

func (h *wsHub) setConn(c *wsClient, conn *websocket.Conn) {
	h.mu.Lock()
	c.conn = conn
	h.mu.Unlock()
}

// setBusy 标记连接在不在处理请求，返回关服务时 false（不再处理新请求）。
func (h *wsHub) setBusy(c *wsClient, busy bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.busy = busy
	if !busy {
		c.idleAt = time.Now()
	}
	return !h.closing
}

// keep 把连接记着的对话改成 size 字节。合计超过上限时断开空闲最久的其他连接；还不够时这条不记，返回 false。
func (h *wsHub) keep(c *wsClient, size int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total += size - c.size
	c.size = size
	limit := h.limit
	if limit <= 0 {
		limit = wsInHistoryCap
	}
	for h.total > limit {
		var victim *wsClient
		for o := range h.clients {
			if o != c && !o.busy && o.size > 0 && (victim == nil || o.idleAt.Before(victim.idleAt)) {
				victim = o
			}
		}
		if victim == nil {
			h.total -= c.size
			c.size = 0
			return false
		}
		h.total -= victim.size
		victim.size = 0
		close(victim.evicted)
	}
	return true
}

// close 让所有连接收尾：不再接新连接，空闲的马上断开，正在生成的响应发完后断开；ctx 到期时还没断开的直接断开。
func (h *wsHub) close(ctx context.Context) {
	drain := h.drainCh()
	h.mu.Lock()
	if !h.closing {
		h.closing = true
		close(drain)
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		h.mu.Lock()
		for c := range h.clients {
			if c.conn != nil {
				_ = c.conn.CloseNow()
			}
		}
		h.mu.Unlock()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// CloseWebSockets 让入站 WebSocket 连接收尾（关服务、在线升级重启前调）：不再接新连接，空闲的马上断开，正在生成的
// 响应发完后断开（关闭码 1012，客户端重连后发完整对话）；ctx 到期时还没断开的直接断开。
func (s *Service) CloseWebSockets(ctx context.Context) {
	s.wsIn.close(ctx)
}

// handleResponsesWS 处理 GET /v1/responses：升级成 WebSocket 后逐个处理客户端发来的请求。
func (s *Service) handleResponsesWS(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.Header().Set("Allow", "POST")
		inboundError(w, r, http.StatusMethodNotAllowed, "use POST, or connect with WebSocket")
		return
	}
	c := &wsClient{hub: &s.wsIn, key: extractAPIKey(r), idleAt: time.Now(), evicted: make(chan struct{})}
	if !s.wsIn.join(c) {
		inboundError(w, r, http.StatusServiceUnavailable, "server is shutting down, retry later")
		return
	}
	defer s.wsIn.leave(c)
	w.Header().Set(headerWSMaxMessage, strconv.Itoa(inboundBodyLimit))
	// 不压缩：客户端提出了 permessage-deflate 也不谈，没谈成时 Codex 客户端照常用（实抓）。
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		slog.DebugContext(r.Context(), "入站 WebSocket 握手失败", "err", err)
		return
	}
	s.wsIn.setConn(c, conn)
	conn.SetReadLimit(inboundBodyLimit)
	slog.DebugContext(r.Context(), "入站 WebSocket 已连上")
	s.serveWS(r, c)
}

// serveWS 读客户端的消息、逐个处理，空闲太久、被要求释放内存、关服务时断开。
func (s *Service) serveWS(r *http.Request, c *wsClient) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	msgs := make(chan []byte, wsInQueue)
	go func() {
		defer cancel() // 连接断了：取消正在处理的请求
		defer close(msgs)
		for {
			typ, data, err := c.conn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				_ = c.conn.Close(websocket.StatusUnsupportedData, "text messages only")
				return
			}
			select {
			case msgs <- data:
			default:
				_ = c.conn.Close(websocket.StatusPolicyViolation, "too many queued requests")
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(wsInPing)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, wsInPong)
				err := c.conn.Ping(pctx)
				pcancel()
				if err != nil && ctx.Err() == nil {
					_ = c.conn.CloseNow()
					return
				}
			}
		}
	}()

	idleFor := s.wsIn.idleTimeout()
	idle := time.NewTimer(idleFor)
	defer idle.Stop()
	first := true
	for {
		select {
		case data, ok := <-msgs:
			if !ok {
				return
			}
			if !s.wsIn.setBusy(c, true) {
				// 关服务：这个请求不处理，客户端重连后重发。
				_ = c.conn.Close(websocket.StatusServiceRestart, "server restarting")
				return
			}
			fatal := s.serveWSRequest(ctx, r, c, data, first)
			first = false
			s.wsIn.setBusy(c, false)
			if fatal {
				return
			}
			idle.Reset(idleFor)
		case <-idle.C:
			_ = c.conn.Close(websocket.StatusNormalClosure, "idle")
			return
		case <-c.evicted:
			_ = c.conn.Close(websocket.StatusNormalClosure, "idle")
			return
		case <-s.wsIn.drainCh():
			_ = c.conn.Close(websocket.StatusServiceRestart, "server restarting")
			return
		}
	}
}

// serveWSRequest 处理一条 response.create，返回 true 时连接要断开（已经关了）。
func (s *Service) serveWSRequest(ctx context.Context, r *http.Request, c *wsClient, data []byte, first bool) (fatal bool) {
	start := time.Now()
	ctx = logx.WithRequestID(ctx, logx.NewRequestID())
	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil || body == nil {
		c.sendError(ctx, http.StatusBadRequest, "message must be a JSON object", 0)
		return false
	}
	var typ string
	_ = json.Unmarshal(body["type"], &typ)
	if typ != "response.create" {
		c.sendError(ctx, http.StatusBadRequest, "unsupported message type: "+typ, 0)
		return false
	}
	delete(body, "type")

	// Key 在连接期间可能被停用、删除或到期，每个请求重新查。
	rec, ok := s.keys.Lookup(c.key)
	if !ok || keyExpired(rec, time.Now()) {
		msg := "invalid API key"
		if ok {
			msg = "API key expired"
		}
		c.sendError(ctx, http.StatusUnauthorized, msg, 0)
		_ = c.conn.Close(websocket.StatusPolicyViolation, msg)
		return true
	}
	s.keys.Touch(rec.ID)
	ctx = context.WithValue(ctx, ctxKeyAPIKey, rec)
	r = r.WithContext(ctx)

	input, known, expanded := c.expand(body)
	// 这次没正常完成时下一个请求不能再指上一个，记着的对话也释放。
	c.last = nil
	kept := false
	defer func() {
		if !kept {
			c.hub.keep(c, 0)
		}
	}()
	raw, err := json.Marshal(body)
	if err != nil {
		c.sendError(ctx, http.StatusBadRequest, "invalid request: "+err.Error(), 0)
		return false
	}
	slog.DebugContext(ctx, "入站 WebSocket 请求", "items", len(input), "known", known, "expanded", expanded, "bytes", len(raw))
	f := topLevel(gjson.ParseBytes(raw), responsesFields)
	requested := strings.TrimSpace(f["model"].String())
	if requested == "" {
		c.sendError(ctx, http.StatusBadRequest, "model: field required", 0)
		return false
	}
	model := s.resolveModel(requested)
	if msg := s.imageOnly(model); msg != "" {
		c.sendError(ctx, http.StatusBadRequest, msg, 0)
		return false
	}
	req := inboundRequest(r, requested, true)
	req.Model, req.ClientWebSocket = model, true
	req.Body, req.Reasoning = s.supportedEffort(ctx, raw, f["reasoning"], model)
	// 视频读取在拼回完整对话之后转（记着的对话是客户端看到的样子），见 videoread.go。
	video, err := s.convertVideoRead(ctx, &req, f["tools"])
	if err != nil {
		c.sendError(ctx, http.StatusBadRequest, err.Error(), 0)
		return false
	}
	req.ServiceTier = relay.NormalizeServiceTier(f["service_tier"].String())
	for _, k := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions"} {
		req.Header.Del(k)
	}
	if !first {
		req.Header.Del(headerTurnState)
	}
	withPromptCacheKey(&req, f["prompt_cache_key"].String())
	withCodexThread(&req, r.Header, f["client_metadata"])
	withContentAffinity(&req)
	if !keyAllowsModel(rec, model) {
		msg := "model " + model + " is not allowed for this API key"
		s.relay.RecordRejected(ctx, req, start, http.StatusForbidden, relay.KindModelNotAllowed, msg)
		c.sendError(ctx, http.StatusForbidden, msg, 0)
		return false
	}
	if status, msg, wait := s.keyQuota(rec, time.Now()); status != 0 {
		s.relay.RecordRejected(ctx, req, start, status, relay.KindKeyQuota, msg)
		c.sendError(ctx, status, msg, wait)
		return false
	}
	var end convert.Digest
	remember := false
	if video != nil {
		end, remember = s.replay.apply(&req)
	}
	resp, err := s.relay.Generate(ctx, req)
	if err != nil {
		re, msg := relayFailure(ctx, err, model, true)
		c.sendErrorCode(ctx, re.Status, msg, re.UpstreamCode, re.RetryAfter)
		return false
	}
	defer resp.Close()
	var output convert.Output
	out, ok := c.stream(ctx, resp.Body, video, &output)
	if ok && known {
		kept = c.remember(out, input)
	}
	if items, done := output.Items(); done && remember {
		s.replay.remember(req.APIKeyID, end, items)
	}
	return false
}

// expand 在 previous_response_id 指的正是这条连接上一个响应时拼回完整输入（上一个请求的完整输入、上游的输出、这次的
// 输入），去掉 previous_response_id，expanded 为 true。返回这次的完整输入；known 为 false 时不知道完整输入（指了别的
// 响应、store 为 true），请求照原样发，也不记。
func (c *wsClient) expand(body map[string]json.RawMessage) (input []json.RawMessage, known, expanded bool) {
	if gjson.ParseBytes(body["store"]).Bool() {
		return nil, false, false
	}
	items, ok := inputItems(body["input"])
	if !ok {
		return nil, false, false
	}
	var prev string
	_ = json.Unmarshal(body["previous_response_id"], &prev)
	if prev == "" {
		return items, true, false
	}
	if c.last == nil || prev != c.last.id {
		return nil, false, false
	}
	full := make([]json.RawMessage, 0, len(c.last.input)+len(c.last.output)+len(items))
	full = append(append(append(full, c.last.input...), c.last.output...), items...)
	raw, err := json.Marshal(full)
	if err != nil {
		return nil, false, false
	}
	body["input"] = raw
	delete(body, "previous_response_id")
	return full, true, true
}

// inputItems 把 Responses 的 input 拆成条目：数组照拆，字符串是一条用户消息，没有时为空。
func inputItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	v := gjson.ParseBytes(raw)
	switch {
	case len(raw) == 0 || v.Type == gjson.Null:
		return nil, true
	case v.Type == gjson.String:
		msg, err := json.Marshal(map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": v.String()}}})
		return []json.RawMessage{msg}, err == nil
	case v.IsArray():
		var items []json.RawMessage
		return items, json.Unmarshal(raw, &items) == nil
	}
	return nil, false
}

// remember 记下完成的响应，给下一个请求拼完整对话；太大或合计超过上限时不记，返回 false。
func (c *wsClient) remember(out wsOutput, input []json.RawMessage) bool {
	size := int64(len(out.id))
	for _, it := range input {
		size += int64(len(it))
	}
	for _, it := range out.items {
		size += int64(len(it))
	}
	if out.id == "" || size > inboundBodyLimit || !c.hub.keep(c, size) {
		return false
	}
	c.last = &wsLast{id: out.id, input: input, output: out.items}
	return true
}

// wsOutput 是一个响应里记下来的部分：ID 和输出条目。
type wsOutput struct {
	id    string
	items []json.RawMessage
}

// stream 把执行层的事件逐个发给客户端，同时记下响应 ID 和输出条目。ok 为 true 表示响应正常完成
// （response.completed）；上游中途出错时补一个 response.failed 事件。video 不为空时事件先转回规范的视频读取再发、
// 再记（记下的是客户端看到的样子），转之前的原始事件交给 output（补回推理用）。
func (c *wsClient) stream(ctx context.Context, body io.Reader, video *videoread.Projector, output *convert.Output) (out wsOutput, ok bool) {
	br := bufio.NewReaderSize(body, 64<<10)
	var items []json.RawMessage
	var final []json.RawMessage
	completed := false
	for {
		line, err := br.ReadBytes('\n')
		if data, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:")); isData {
			data = bytes.TrimLeft(data, " ")
			if video != nil {
				output.Event(data)
				data = video.Event(data) // 为 nil 时这个事件不发
			}
			if data != nil {
				switch gjson.GetBytes(data, "type").String() {
				case "response.created":
					out.id = gjson.GetBytes(data, "response.id").String()
				case "response.output_item.done":
					if i := int(gjson.GetBytes(data, "output_index").Int()); i >= 0 && i < 1<<16 {
						for len(items) <= i {
							items = append(items, nil)
						}
						items[i] = json.RawMessage(gjson.GetBytes(data, "item").Raw)
					}
				case "response.completed":
					completed = true
					if out.id == "" {
						out.id = gjson.GetBytes(data, "response.id").String()
					}
					for _, it := range gjson.GetBytes(data, "response.output").Array() {
						final = append(final, json.RawMessage(it.Raw))
					}
				}
				if werr := c.conn.Write(ctx, websocket.MessageText, data); werr != nil {
					return out, false
				}
			}
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			if re := relay.StreamFailure(err); re != nil {
				_ = c.conn.Write(ctx, websocket.MessageText, openai.ResponseFailed(out.id, re.Status, re.UpstreamCode, re.Message))
			}
			return out, false
		}
		break
	}
	// 输出以逐条完成的为准（和客户端看到的一样），一条都没有时用 response.completed 里的。
	for _, it := range items {
		if it != nil {
			out.items = append(out.items, it)
		}
	}
	if len(out.items) == 0 {
		out.items = final
	}
	return out, completed
}

// sendError 发一个错误事件：Responses 的错误体加上状态码（Codex 客户端按 status 认 WebSocket 上的错误），
// 要客户端等一会儿时带上 retry-after。
func (c *wsClient) sendError(ctx context.Context, status int, msg string, retryAfter time.Duration) {
	c.sendErrorCode(ctx, status, msg, "", retryAfter)
}

// sendErrorCode 同 sendError，带上错误代码（code，为空时不带）。
func (c *wsClient) sendErrorCode(ctx context.Context, status int, msg, code string, retryAfter time.Duration) {
	ev := openai.ErrorBodyCode(status, msg, code)
	ev["type"] = "error"
	ev["status"] = status
	if retryAfter > 0 {
		ev["headers"] = map[string]string{"retry-after": strconv.Itoa(int(math.Ceil(retryAfter.Seconds())))}
	}
	raw, _ := json.Marshal(ev)
	_ = c.conn.Write(ctx, websocket.MessageText, raw)
}
