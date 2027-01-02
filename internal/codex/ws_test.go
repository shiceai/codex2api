package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/upstream"
)

// wsBackend 是假的 Codex 生成接口：GET 升级成 WebSocket，按帧回事件；POST 是 HTTP 的回落。
type wsBackend struct {
	t          *testing.T
	mu         sync.Mutex
	handshakes []http.Header
	frames     []map[string]any
	posts      []http.Header
	// handshakeStatus 非 0 时握手回这个状态码；compress 为真时接受压缩扩展（压缩发出的消息，沿用上文）。
	handshakeStatus int
	compress        bool
	maxMsg          string
	// drop 为真时收到帧后直接断开；limit 为真时回连接数已满的错误；rejectPrev 为真时带 previous_response_id 的帧回 400
	// （错误代码是 rejectCode，为空时是找不到上一个响应）。
	drop       bool
	limit      bool
	rejectPrev bool
	rejectCode string
	setCookie  string
	// strict 为真时和上游一样拒绝认不出的推理条目（见 reasoningError），HTTP 和 WebSocket 都是；postBodies 是收到的
	// HTTP 请求体。
	strict     bool
	postBodies []map[string]any
	// postTurnState 非空时 HTTP 的回复带上这个轮次状态。
	postTurnState string
	// served 非空时 HTTP 的回复和握手响应带 openai-model；servedEvent 非空时元数据事件的 headers 里带。
	served, servedEvent string
}

func (f *wsBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/backend-api"+responsesPath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.setCookie != "" {
		w.Header().Add("Set-Cookie", f.setCookie)
	}
	if r.Method == http.MethodPost {
		f.mu.Lock()
		f.posts = append(f.posts, r.Header.Clone())
		ts, served, strict := f.postTurnState, f.served, f.strict
		f.mu.Unlock()
		if strict {
			var body map[string]any
			zr, err := zstd.NewReader(r.Body)
			if err != nil {
				f.t.Error(err)
				return
			}
			defer zr.Close()
			if err := json.NewDecoder(zr).Decode(&body); err != nil {
				f.t.Errorf("请求体不是 zstd 压缩的 JSON：%v", err)
			}
			f.mu.Lock()
			f.postBodies = append(f.postBodies, body)
			f.mu.Unlock()
			if status, e := reasoningError(body); status != 0 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":`+e+`}`)
				return
			}
		}
		if ts != "" {
			w.Header().Set(headerTurnState, ts)
		}
		if served != "" {
			w.Header().Set(headerServedModel, served)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http\",\"output\":[]}}\n\n")
		return
	}
	f.mu.Lock()
	f.handshakes = append(f.handshakes, r.Header.Clone())
	status, maxMsg, served := f.handshakeStatus, f.maxMsg, f.served
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if served != "" {
		w.Header().Set(headerServedModel, served)
	}
	if maxMsg != "" {
		w.Header().Set("X-Codex-Websocket-Max-Message-Bytes", maxMsg)
	}
	w.Header().Set("X-Oai-Request-Id", "ws-req-1")
	mode := websocket.CompressionDisabled
	if f.compress {
		mode = websocket.CompressionContextTakeover
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: mode})
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx := context.Background()
	var opened, search bool
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var frame map[string]any
		if err := json.Unmarshal(data, &frame); err != nil {
			f.t.Errorf("帧不是 JSON：%s", data)
			return
		}
		f.mu.Lock()
		f.frames = append(f.frames, frame)
		n := len(f.frames)
		drop, limit, rejectPrev, rejectCode, servedEvent := f.drop, f.limit, f.rejectPrev, f.rejectCode, f.servedEvent
		badStatus, badError := 0, ""
		if f.strict {
			badStatus, badError = reasoningError(frame)
		}
		f.mu.Unlock()
		if rejectCode == "" {
			rejectCode = "previous_response_not_found"
		}
		// 和上游一样只认第一帧声明的联网搜索：之后的帧再声明时不回事件、正常关闭连接（真号实测）。
		declares := strings.Contains(string(data), `"type":"web_search"`)
		if !opened {
			opened, search = true, declares
		} else if declares && !search {
			_ = c.Close(websocket.StatusNormalClosure, "")
			return
		}
		var events []string
		switch {
		case drop:
			return
		case badStatus != 0:
			events = []string{fmt.Sprintf(`{"type":"error","status":%d,"error":%s}`, badStatus, badError)}
		case limit:
			events = []string{`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"websocket_connection_limit_reached","message":"limit"}}`}
		case rejectPrev && frame["previous_response_id"] != nil:
			events = []string{`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"` + rejectCode +
				`","message":"rejected"}}`}
		default:
			events = wsEvents(n)
			if servedEvent != "" {
				events[1] = strings.Replace(events[1], `"x-models-etag":"e"`, `"x-models-etag":"e","openai-model":"`+servedEvent+`"`, 1)
			}
		}
		for _, ev := range events {
			if err := c.Write(ctx, websocket.MessageText, []byte(ev)); err != nil {
				return
			}
		}
	}
}

// wsEvents 是第 n 个请求的一组正常事件（顺序照实抓）：额度、轮次状态、创建、一条输出、计时、完成。
func wsEvents(n int) []string {
	item := fmt.Sprintf(`{"type":"message","id":"msg_%d","role":"assistant","status":"completed","server_only":1,`+
		`"content":[{"type":"output_text","text":"hi %d","annotations":[],"logprobs":[]}]}`, n, n)
	return []string{
		`{"type":"codex.rate_limits","additional_rate_limits":null,"plan_type":"free","rate_limits":{"allowed":true,"limit_reached":false,` +
			`"primary":{"reset_after_seconds":100,"reset_at":1800000100,"used_percent":2,"window_minutes":43200},"secondary":null}}`,
		fmt.Sprintf(`{"type":"codex.response.metadata","headers":{"x-codex-turn-state":"ts-%d","x-models-etag":"e"}}`, n),
		fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d"}}`, n),
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`,
		fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"delta":"hi %d"}`, n),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, item),
		`{"type":"responsesapi.websocket_timing","timing_metrics":{}}`,
		fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":[%s],`+
			`"usage":{"input_tokens":5,"output_tokens":2}}}`, n, item),
	}
}

func newWSAdapter(t *testing.T, f *wsBackend) (*Adapter, *http.Client) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	a := &Adapter{backend: srv.URL + "/backend-api"}
	t.Cleanup(func() {
		a.ws.mu.Lock()
		for _, c := range a.ws.conns {
			c.kill()
		}
		a.ws.mu.Unlock()
		srv.Close()
	})
	return a, srv.Client()
}

var wsAccount = upstream.Account{ID: 7, Credential: (&credential{AccessToken: "at", AccountID: "acct-1", InstallationID: "inst-1"}).encode()}

func wsRequest(conv string, input string, h http.Header) *upstream.Request {
	return &upstream.Request{Model: "gpt-5.5", Body: []byte(`{"model":"m","input":` + input + `,"prompt_cache_key":"pk"}`),
		Header: h, Conversation: conv, WebSocket: true, WebSocketWait: 5 * time.Second}
}

// readAll 读完事件流，返回交出的事件类型。
func readAll(t *testing.T, call *upstream.Call) []string {
	t.Helper()
	raw, err := io.ReadAll(call.Stream)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("读事件流：%v", err)
	}
	var types []string
	for _, line := range strings.Split(string(raw), "\n") {
		if typ, ok := strings.CutPrefix(line, "event: "); ok {
			types = append(types, typ)
		}
	}
	return types
}

const (
	user1 = `{"type":"message","role":"user","content":[{"type":"input_text","text":"q1"}]}`
	user2 = `{"type":"message","role":"user","content":[{"type":"input_text","text":"q2"}]}`
	// echo1 是客户端回传的第一次输出：键的顺序不同，没有上游独有的字段。
	echo1 = `{"content":[{"logprobs":[],"annotations":[],"text":"hi 1","type":"output_text"}],"status":"completed","role":"assistant","id":"msg_1","type":"message"}`
)

// 同一对话的请求走同一条 WebSocket 连接：握手照实抓的形态，事件转成和 HTTP 一样的事件流（内部事件不交出），额度和
// 轮次状态照响应头给；第二次请求的历史以上一次的输入加输出开头时只发新增的部分，带 previous_response_id。
func TestSendWebSocket(t *testing.T) {
	f := &wsBackend{compress: true}
	a, hc := newWSAdapter(t, f)
	ctx := context.Background()
	client := http.Header{headerLite: {"true"}, "Session-Id": {"01a259a5-7930-7590-92fe-2a10aef5cb60"}}

	call, err := a.Send(ctx, hc, wsAccount, "at-live", wsRequest("conv-1", "["+user1+"]", client))
	if err != nil {
		t.Fatal(err)
	}
	if call.Proto != "websocket" || call.Reused || call.Incremental || call.RequestID != "resp_1" ||
		call.ClientHeader.Get(headerTurnState) != "ts-1" || call.ModelsTag != "e" {
		t.Fatalf("响应不对：proto=%s reused=%v incremental=%v id=%s header=%v", call.Proto, call.Reused, call.Incremental,
			call.RequestID, call.ClientHeader)
	}
	if call.Conn.Reused || call.Conn.SentAt.IsZero() || call.Conn.Wait < 0 {
		t.Errorf("第一次应记为新建连接、带发出时间：%+v", call.Conn)
	}
	if got := readAll(t, call); strings.Join(got, ",") != "response.created,response.output_item.added,response.output_text.delta,"+
		"response.output_item.done,response.completed" {
		t.Fatalf("交出的事件不对：%v", got)
	}
	if u := call.Stream.Usage(); u == nil || u.InputTokens != 5 || u.OutputTokens != 2 {
		t.Fatalf("用量不对：%+v", u)
	}
	ws, ok := a.QuotaFromHeader(call.Header, nil, time.Unix(1_800_000_000, 0))
	if !ok || len(ws) != 1 || ws[0].Remaining != 0.98 || ws[0].Period != 30*24*time.Hour {
		t.Fatalf("额度应取自 codex.rate_limits：%+v %v", ws, ok)
	}
	if owner, ok := a.turns.owner("ts-1", a.clock()); !ok || owner != wsAccount.ID {
		t.Errorf("轮次状态应记在这个账号上")
	}
	h := f.handshakes[0]
	for k, want := range map[string]string{"Authorization": "Bearer at-live", "Openai-Beta": wsBeta, "Sec-Websocket-Extensions": wsExtensions,
		"Originator": clientOriginator, "Version": builtinVersion, "X-Codex-Installation-Id": "inst-1", "X-Codex-Routing-Hint": "model=gpt-5.5"} {
		if got := h.Get(k); got != want {
			t.Errorf("握手头 %s = %q，应为 %q", k, got, want)
		}
	}
	if h.Get(headerLite) != "" || h.Get("Session-Id") == "" || h.Get("Session-Id") == client.Get("Session-Id") {
		t.Errorf("Lite 不放握手头、会话 ID 应按账号映射：%v", h)
	}
	frame := f.frames[0]
	meta, _ := frame["client_metadata"].(map[string]any)
	if frame["type"] != "response.create" || frame["model"] != "gpt-5.5" || frame["previous_response_id"] != nil ||
		meta["ws_request_header_x_openai_internal_codex_responses_lite"] != "true" || meta["x-codex-ws-stream-request-start-ms"] == nil {
		t.Fatalf("第一个帧不对：%v", frame)
	}

	call, err = a.Send(ctx, hc, wsAccount, "at-live", wsRequest("conv-1", "["+user1+","+echo1+","+user2+"]", client))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	if len(f.handshakes) != 1 {
		t.Fatalf("应复用连接，握手了 %d 次", len(f.handshakes))
	}
	frame = f.frames[1]
	if input, _ := frame["input"].([]any); frame["previous_response_id"] != "resp_1" || len(input) != 1 {
		t.Fatalf("第二个帧应只带新增的条目和 previous_response_id：%v", frame)
	}
	if !call.Reused || !call.Incremental || !call.Conn.Reused || call.Conn.SentAt.IsZero() {
		t.Errorf("第二次应记为复用连接、增量发送：reused=%v incremental=%v conn=%+v", call.Reused, call.Incremental, call.Conn)
	}

	// 历史改过（第一条换了内容）：不续接，发完整历史。
	call, err = a.Send(ctx, hc, wsAccount, "at-live", wsRequest("conv-1", "["+user2+","+echo1+","+user2+"]", client))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, call)
	frame = f.frames[2]
	if input, _ := frame["input"].([]any); frame["previous_response_id"] != nil || len(input) != 3 {
		t.Fatalf("历史对不上时应发完整历史：%v", frame)
	}
	if !call.Reused || call.Incremental {
		t.Errorf("第三次应记为复用连接、完整发送：reused=%v incremental=%v", call.Reused, call.Incremental)
	}
	if len(f.posts) != 0 {
		t.Fatalf("不应走 HTTP：%d", len(f.posts))
	}
}

// 每个账号最多留调度设置给的条数（没给时 wsIdlePerAccount）的空闲连接，多出的关掉闲置最久的；别的账号的不受影响。
func TestWebSocketIdlePerAccount(t *testing.T) {
	t.Run("default", func(t *testing.T) { testWebSocketIdle(t, 0, wsIdlePerAccount) })
	t.Run("setting", func(t *testing.T) { testWebSocketIdle(t, 3, 3) })
}

func testWebSocketIdle(t *testing.T, setting, want int) {
	a, hc := newWSAdapter(t, &wsBackend{})
	ctx := context.Background()
	other := upstream.Account{ID: 8, Credential: wsAccount.Credential}
	send := func(acc upstream.Account, conv string) {
		t.Helper()
		req := wsRequest(conv, "["+user1+"]", nil)
		req.WebSocketIdle = setting
		call, err := a.Send(ctx, hc, acc, "at-live", req)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, call)
		if call.Proto != "websocket" {
			t.Fatalf("%s 应走 WebSocket：%s", conv, call.Proto)
		}
	}
	send(other, "conv-other")
	for i := range want + 2 {
		send(wsAccount, fmt.Sprintf("conv-%d", i))
	}
	a.ws.mu.Lock()
	defer a.ws.mu.Unlock()
	n := 0
	for k := range a.ws.conns {
		if k.account == wsAccount.ID {
			n++
		}
	}
	_, first := a.ws.conns[wsKey{wsAccount.ID, "conv-0", "gpt-5.5"}]
	_, last := a.ws.conns[wsKey{wsAccount.ID, fmt.Sprintf("conv-%d", want+1), "gpt-5.5"}]
	_, kept := a.ws.conns[wsKey{other.ID, "conv-other", "gpt-5.5"}]
	if n != want || first || !last || !kept {
		t.Fatalf("空闲连接应留 %d 条、关掉最早的：n=%d first=%v last=%v other=%v", want, n, first, last, kept)
	}
}

// 第一帧（预热也算）没声明联网搜索的连接，要搜索时换一条新连接；第一帧带搜索的连接之后搜不搜都复用。
func TestSendWebSocketSearch(t *testing.T) {
	f := &wsBackend{}
	a, hc := newWSAdapter(t, f)
	ctx := context.Background()
	send := func(conv, body string) *upstream.Call {
		t.Helper()
		req := wsRequest(conv, "[]", http.Header{})
		req.Body = []byte(body)
		call, err := a.Send(ctx, hc, wsAccount, "at-live", req)
		if err != nil || call.Proto != "websocket" {
			t.Fatalf("应经 WebSocket 发出：%v %+v", err, call)
		}
		readAll(t, call)
		return call
	}
	search := `"tools":[{"type":"web_search"}]`

	send("conv-1", `{"model":"m","input":[`+user1+`]}`)
	call := send("conv-1", `{"model":"m",`+search+`,"input":[`+user1+`,`+echo1+`,`+user2+`]}`)
	if len(f.handshakes) != 2 || call.Reused {
		t.Fatalf("后加搜索应换新连接：握手 %d 次，reused=%v", len(f.handshakes), call.Reused)
	}
	send("conv-1", `{"model":"m","input":[`+user2+`]}`)
	call = send("conv-1", `{"model":"m",`+search+`,"input":[`+user1+`]}`)
	if len(f.handshakes) != 2 || !call.Reused {
		t.Fatalf("第一帧带搜索的连接应一直复用：握手 %d 次，reused=%v", len(f.handshakes), call.Reused)
	}

	// 官方 CLI 的写法：预热不带工具，正式请求在 additional_tools 条目里声明工具。
	send("conv-2", `{"model":"m","generate":false,"input":[]}`)
	send("conv-2", `{"model":"m","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"web_search"}]},`+user1+`]}`)
	if len(f.handshakes) != 4 {
		t.Fatalf("预热之后声明搜索应换新连接：握手 %d 次", len(f.handshakes))
	}
	if last := f.frames[len(f.frames)-1]; last["previous_response_id"] != nil {
		t.Fatalf("新连接上没有预热的响应，不应带 previous_response_id：%v", last)
	}
	if len(f.posts) != 0 {
		t.Fatalf("不应走 HTTP：%d", len(f.posts))
	}
}

// 不能或不该用 WebSocket 时走 HTTP：没开、没有对话、握手被拒、帧超过上限、连接在用、
// 上游不让开请求、续接被拒、不等建连。
func TestSendWebSocketFallback(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, f *wsBackend, a *Adapter, hc *http.Client, req *upstream.Request) *upstream.Call {
		t.Helper()
		call, err := a.Send(ctx, hc, wsAccount, "at", req)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, call)
		return call
	}
	// 改走 HTTP 时发的是改写好的完整请求体：没有帧才有的字段，input 有 n 条。
	httpSent := func(t *testing.T, call *upstream.Call, n int) {
		t.Helper()
		var b map[string]any
		if err := json.Unmarshal(call.Sent, &b); err != nil {
			t.Fatal(err)
		}
		meta, _ := b["client_metadata"].(map[string]any)
		if input, _ := b["input"].([]any); call.Proto == "websocket" || b["type"] != nil || b["previous_response_id"] != nil ||
			meta["x-codex-ws-stream-request-start-ms"] != nil || len(input) != n {
			t.Fatalf("改走 HTTP 时应发原样的请求体：%s", call.Sent)
		}
	}
	cases := []struct {
		name       string
		f          *wsBackend
		req        *upstream.Request
		handshakes int
	}{
		{"off", &wsBackend{}, &upstream.Request{Model: "m", Body: []byte(`{"input":[]}`), Conversation: "c"}, 0},
		{"no conversation", &wsBackend{}, &upstream.Request{Model: "m", Body: []byte(`{"input":[]}`), WebSocket: true}, 0},
		{"rejected", &wsBackend{handshakeStatus: http.StatusUnauthorized}, wsRequest("c", "[]", nil), 1},
		{"too big", &wsBackend{maxMsg: "100"}, wsRequest("c", "["+user1+"]", nil), 1},
		{"limit", &wsBackend{limit: true}, wsRequest("c", "[]", nil), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, hc := newWSAdapter(t, tc.f)
			call := run(t, tc.f, a, hc, tc.req)
			if len(tc.f.posts) != 1 || len(tc.f.handshakes) != tc.handshakes {
				t.Fatalf("应走 HTTP：posts=%d handshakes=%d", len(tc.f.posts), len(tc.f.handshakes))
			}
			var given struct{ Input []any }
			_ = json.Unmarshal(tc.req.Body, &given)
			httpSent(t, call, len(given.Input))
			// 开着 WebSocket 时改走 HTTP 也带 version，关了不带（实抓）。
			want := builtinVersion
			if !tc.req.WebSocket {
				want = ""
			}
			if got := tc.f.posts[0].Get("Version"); got != want {
				t.Fatalf("HTTP 请求的 version = %q，应为 %q", got, want)
			}
		})
	}

	t.Run("busy", func(t *testing.T) {
		f := &wsBackend{}
		a, hc := newWSAdapter(t, f)
		first, err := a.Send(ctx, hc, wsAccount, "at", wsRequest("c", "[]", nil))
		if err != nil || first.Proto != "websocket" {
			t.Fatalf("第一个请求应走 WebSocket：%v %v", first, err)
		}
		run(t, f, a, hc, wsRequest("c", "[]", nil))
		if len(f.posts) != 1 {
			t.Fatalf("连接在用时应走 HTTP")
		}
		readAll(t, first)
		run(t, f, a, hc, wsRequest("c", "[]", nil))
		if len(f.posts) != 1 || len(f.handshakes) != 1 || len(f.frames) != 2 {
			t.Fatalf("用完后应复用连接：posts=%d handshakes=%d frames=%d", len(f.posts), len(f.handshakes), len(f.frames))
		}
	})

	// 不等建连：这次走 HTTP，连接在后台建好后留给同一对话的下一个请求。
	t.Run("not waiting", func(t *testing.T) {
		f := &wsBackend{}
		a, hc := newWSAdapter(t, f)
		req := wsRequest("c", "[]", nil)
		req.WebSocketWait = 0
		run(t, f, a, hc, req)
		if len(f.posts) != 1 {
			t.Fatalf("不等建连时应走 HTTP：posts=%d", len(f.posts))
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			a.ws.mu.Lock()
			n := len(a.ws.conns)
			a.ws.mu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("连接没有留在池里")
			}
		}
		req = wsRequest("c", "[]", nil)
		req.WebSocketWait = 0
		run(t, f, a, hc, req)
		if len(f.posts) != 1 || len(f.handshakes) != 1 || len(f.frames) != 1 {
			t.Fatalf("下一个请求应用建好的连接：posts=%d handshakes=%d frames=%d", len(f.posts), len(f.handshakes), len(f.frames))
		}
	})

	t.Run("continuation rejected", func(t *testing.T) {
		f := &wsBackend{rejectPrev: true}
		a, hc := newWSAdapter(t, f)
		run(t, f, a, hc, wsRequest("c", "["+user1+"]", nil))
		call := run(t, f, a, hc, wsRequest("c", "["+user1+","+echo1+","+user2+"]", nil))
		if len(f.posts) != 1 || len(f.frames) != 2 || f.frames[1]["previous_response_id"] != "resp_1" {
			t.Fatalf("续接被拒后应带完整历史走 HTTP：posts=%d frames=%d", len(f.posts), len(f.frames))
		}
		httpSent(t, call, 3)
	})

	// 增量续接的请求内容被拦、上下文超长：和续接无关，不改走 HTTP 重发，错误照常交给执行层。
	t.Run("continuation flagged", func(t *testing.T) {
		for _, code := range []string{"cyber_policy", "context_length_exceeded"} {
			f := &wsBackend{rejectPrev: true, rejectCode: code}
			a, hc := newWSAdapter(t, f)
			run(t, f, a, hc, wsRequest("c", "["+user1+"]", nil))
			call, err := a.Send(ctx, hc, wsAccount, "at", wsRequest("c", "["+user1+","+echo1+","+user2+"]", nil))
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(call.Stream)
			var se *upstream.StreamError
			if !errors.As(err, &se) || se.Kind != upstream.KindClientError || se.Status != http.StatusBadRequest || se.Reason != code {
				t.Fatalf("%s：应把错误交给执行层：%v", code, err)
			}
			if len(f.posts) != 0 || len(f.frames) != 2 {
				t.Fatalf("%s：不应改走 HTTP 重发：posts=%d frames=%d", code, len(f.posts), len(f.frames))
			}
		}
	})

	t.Run("breaker", func(t *testing.T) {
		f := &wsBackend{handshakeStatus: http.StatusBadGateway}
		a, hc := newWSAdapter(t, f)
		for i := range wsBreakerFailures + 2 {
			run(t, f, a, hc, wsRequest(fmt.Sprint("c", i), "[]", nil))
		}
		if len(f.handshakes) != wsBreakerFailures || len(f.posts) != wsBreakerFailures+2 {
			t.Fatalf("连续建连失败后应暂停 WebSocket：handshakes=%d posts=%d", len(f.handshakes), len(f.posts))
		}
	})
}

// 帧发出后连接断开、没收到事件：上游可能已经在处理，不回落 HTTP，交给执行层按连接失败处理（不当成没发出）。
func TestSendWebSocketDropped(t *testing.T) {
	f := &wsBackend{drop: true}
	a, hc := newWSAdapter(t, f)
	_, err := a.Send(context.Background(), hc, wsAccount, "at", wsRequest("c", "[]", nil))
	if err == nil || outbound.IsNotSent(err) || len(f.posts) != 0 {
		t.Fatalf("应返回连接失败：%v posts=%d", err, len(f.posts))
	}
	a.ws.mu.Lock()
	n := len(a.ws.conns)
	a.ws.mu.Unlock()
	if n != 0 {
		t.Fatalf("断开的连接应移出池")
	}
}

// 上游发的 Cookie 只记要带回的几个，生成请求（HTTP 和握手）带上，过期的不带。
func TestCookies(t *testing.T) {
	f := &wsBackend{setCookie: "__cf_bm=bm1; Path=/; Max-Age=1800"}
	a, hc := newWSAdapter(t, f)
	now := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { return now }
	req := &upstream.Request{Model: "m", Body: []byte(`{"input":[]}`)}
	for range 2 {
		call, err := a.Send(context.Background(), hc, wsAccount, "at", req)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, call)
	}
	if f.posts[0].Get("Cookie") != "" || f.posts[1].Get("Cookie") != "__cf_bm=bm1" {
		t.Fatalf("第二个请求应带上记下的 Cookie：%q %q", f.posts[0].Get("Cookie"), f.posts[1].Get("Cookie"))
	}
	var j cookieJar
	j.note(1, http.Header{"Set-Cookie": {"__oailb=x; Max-Age=3600", "_cfuvid=u; Path=/", "oai-did=d; Expires=Thu, 01 Jan 1970 00:00:00 GMT"}}, now)
	if got := j.header(1, now); got != "__oailb=x; _cfuvid=u" && got != "_cfuvid=u; __oailb=x" {
		t.Fatalf("只记要带回的、没过期的：%q", got)
	}
	now = now.Add(time.Hour)
	if got := a.cookies.header(wsAccount.ID, now); got != "" {
		t.Fatalf("过期的 Cookie 不带：%q", got)
	}
}

// Cookie 按账号记下的顺序带：同一个账号换值不改顺序，新加的插在随机位置；不同账号的顺序不同（不按名字排）。
func TestCookieOrder(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	set := http.Header{"Set-Cookie": {"__oailb=a; Max-Age=3600", "__cflb=b; Max-Age=3600", "__cf_bm=c; Max-Age=1800", "_cfuvid=d; Path=/"}}
	orders := map[string]bool{}
	for i := range 40 {
		var j cookieJar
		id := int64(i)
		j.note(id, set, now)
		first := j.header(id, now)
		if strings.Count(first, "; ") != 3 {
			t.Fatalf("四个 Cookie 都要带：%q", first)
		}
		j.note(id, http.Header{"Set-Cookie": {"__cf_bm=c2; Max-Age=1800"}}, now)
		again := j.header(id, now)
		if strings.ReplaceAll(again, "c2", "c") != first {
			t.Fatalf("换值不应改顺序：%q → %q", first, again)
		}
		orders[strings.Join(cookieNames(first), ",")] = true
	}
	if len(orders) < 5 {
		t.Fatalf("顺序应随账号随机：只有 %d 种", len(orders))
	}
}

func cookieNames(h string) []string {
	var names []string
	for _, p := range strings.Split(h, "; ") {
		name, _, _ := strings.Cut(p, "=")
		names = append(names, name)
	}
	return names
}

// 续接的摘要按官方客户端保留的字段比较：键的顺序、上游独有的字段不影响，内容、宿主记下的工具结果不同时不一样。
func TestContinuationDigest(t *testing.T) {
	parse := func(s string) any {
		var v any
		if err := decodeNumbers([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	sum := func(s string, input bool) [32]byte {
		return itemDigest(parse(s), input)
	}
	out := `{"type":"message","id":"msg_1","role":"assistant","status":"completed","server_only":1,"content":[{"type":"output_text","text":"hi 1","annotations":[],"logprobs":[]}]}`
	if sum(out, false) != sum(echo1, true) {
		t.Errorf("上游的输出和客户端回传的应当一样")
	}
	if sum(out, false) == sum(strings.Replace(echo1, "hi 1", "hi 2", 1), true) {
		t.Errorf("内容不同应当不一样")
	}
	call := `{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}`
	withResult := `{"type":"function_call","call_id":"c1","name":"f","arguments":"{}","internal_chat_message_metadata_passthrough":` +
		`{"executed_tool_calls":[{"name":"f","arguments":"{}","tool_result_metadata":{"ok":true}}]}}`
	if sum(call, false) != sum(call, true) || sum(withResult, true) == sum(call, true) {
		t.Errorf("宿主记下的工具结果只在客户端回传的条目里比较")
	}
	if sum(`{"type":"reasoning","id":"r","summary":[]}`, true) != sum(`{"type":"reasoning","id":"r","summary":[],"content":[]}`, true) {
		t.Errorf("空的 reasoning.content 和没有一样")
	}
	if sum(`{"type":"unknown","a":1}`, true) == sum(`{"type":"unknown","a":2}`, true) {
		t.Errorf("不认识的类型按原值比较")
	}
}

// 帧直接用改写好的对象拼，不再把请求体编码后解析一遍：和按编码后的请求体重新解析拼出的帧逐字节相同、续接的摘要相同；
// 改写好的对象本身不变（没发出去时照它走 HTTP）。
func TestWSFrameFromPrepared(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	client := http.Header{headerLite: {"true"}}
	history := user1 + `,{"type":"reasoning","status":"completed","encrypted_content":"enc","content":[{"type":"reasoning_text","text":"x"}],"summary":[]},` +
		`{"type":"function_call","call_id":"c1","name":"f","arguments":"{\"n\":12345678901234567890}"},` +
		`{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}`
	body := func(input string) []byte {
		return []byte(`{"model":"x","input":[` + input + `],"stream":false,"temperature":0.2,"service_tier":"priority",` +
			`"tools":[{"type":"web_search_preview"},{"type":"function","name":"f","parameters":{"type":"object","properties":{"n":{"type":"integer","maximum":1e300}}}}],` +
			`"reasoning":{"effort":"high"},"include":["reasoning.encrypted_content"],"prompt_cache_key":"pk",` +
			`"client_metadata":{"session_id":"s1","note":"<a>&amp;</a>","k":1.50}}`)
	}
	completed := []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[` + echo1 + `]}}`)
	// frames 按两轮拼帧：decoded 为真时照原来的做法，先编码再解析出对象。
	frames := func(decoded bool) (out [][]byte, next continuation, continued bool) {
		var s continuation
		for i, raw := range [][]byte{body(history), body(history + "," + echo1 + "," + user2)} {
			prepared, err := prepareBody(raw, "m", "inst", nil, "", false)
			if err != nil {
				t.Fatal(err)
			}
			sent, err := marshalJSON(prepared)
			if err != nil {
				t.Fatal(err)
			}
			if decoded {
				prepared = nil
				if err := decodeNumbers(sent, &prepared); err != nil {
					t.Fatal(err)
				}
			}
			msg := wsFrame(prepared, client, now)
			next, continued, _ = s.begin(msg, "conv")
			msg["type"] = "response.create"
			frame, err := marshalJSON(msg)
			if err != nil {
				t.Fatal(err)
			}
			if after, _ := marshalJSON(prepared); string(after) != string(sent) {
				t.Fatalf("第 %d 轮：拼帧改了改写好的请求体：\n%s\n%s", i+1, sent, after)
			}
			out = append(out, frame)
			s = next
			s.observe("response.completed", completed)
		}
		return out, next, continued
	}
	got, gotNext, gotCont := frames(false)
	want, wantNext, wantCont := frames(true)
	for i := range want {
		if string(got[i]) != string(want[i]) {
			t.Errorf("第 %d 轮的帧不同：\n%s\n%s", i+1, got[i], want[i])
		}
	}
	if !gotCont || !wantCont || gotNext.hist == nil || wantNext.hist == nil || gotNext.hist.input != wantNext.hist.input {
		t.Fatalf("第二轮应续接、摘要相同：%v %v", gotCont, wantCont)
	}
	var second map[string]any
	if err := json.Unmarshal(got[1], &second); err != nil {
		t.Fatal(err)
	}
	if input, _ := second["input"].([]any); second["previous_response_id"] != "resp_1" || len(input) != 1 {
		t.Fatalf("第二轮应只带新增的条目：%s", got[1])
	}
}

// 连接上前后两次请求不决定续接的顶层字段变了时列出来：字符串说明前多少字节相同，对象按键比较；每次的发出时间、
// 决定续接的字段、输入不算；连接上第一个请求、没变时为空。
func TestContinuationDrift(t *testing.T) {
	inst := strings.Repeat("a", 600)
	body := func(instructions, extra string, start int) map[string]any {
		var v map[string]any
		raw := `{"model":"m","tools":[],"instructions":"` + instructions + `","client_metadata":{"k":"v","` + wsStartKey + `":"` +
			strconv.Itoa(start) + `"}` + extra + `,"input":[` + user1 + `]}`
		if err := decodeNumbers([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	s, _, _ := continuation{}.begin(body(inst, ``, 1), "conv")
	if d := (continuation{}).drift(s.others); d != nil {
		t.Fatalf("连接上第一个请求不比较：%v", d)
	}
	s.observe("response.completed", []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[`+echo1+`]}}`))
	same, _, _ := s.begin(body(inst, ``, 2), "conv")
	if d := s.drift(same.others); d != nil {
		t.Fatalf("只有发出时间不同时不算变了：%v", d)
	}
	changed := inst[:300] + "b" + inst[301:]
	next, _, _ := s.begin(body(changed, `,"max_output_tokens":100,"tools":[{"type":"web_search"}]`, 3), "conv")
	want := "instructions（字符串 600 字节，前 256 字节相同）；max_output_tokens（无 → 数字）"
	if d := strings.Join(s.drift(next.others), "；"); d != want {
		t.Fatalf("变了的字段：\n%s\n%s", d, want)
	}
	next, _, _ = s.begin(body(inst+"c", `,"client_metadata":{"k":"w"}`, 4), "conv")
	want = "client_metadata.k（字符串 1 字节，内容不同）；instructions（字符串 600 字节 → 字符串 601 字节，前 512 字节相同）"
	if d := strings.Join(s.drift(next.others), "；"); d != want {
		t.Fatalf("变了的字段：\n%s\n%s", d, want)
	}
}

// WebSocket 上的错误事件在顶层带状态码和响应头时照非 2xx 的响应分类。
func TestClassifyWebSocketError(t *testing.T) {
	a := &Adapter{}
	f := a.classifyEvent([]byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"limit"},` +
		`"headers":{"x-codex-primary-reset-at":"1800000100"}}`))
	if f.Status != http.StatusTooManyRequests || f.Kind != upstream.KindQuotaExhausted {
		t.Fatalf("分类不对：%+v", f)
	}
	f = a.classifyEvent([]byte(`{"type":"error","status":429,"error":{"type":"rate_limit_exceeded","message":"slow"}}`))
	if f.Status != http.StatusTooManyRequests || f.Kind != upstream.KindRateLimit {
		t.Fatalf("分类不对：%+v", f)
	}
}

// 续接不上时说明原因：请求设置变了、上游输出的条目客户端回传得不一样（哪个字段、形状怎么变）、带了宿主记下的工具结果、
// 历史变短、上一次的输出没记全；新连接和能续接时没有原因。
func TestContinuationMiss(t *testing.T) {
	const (
		reasoning = `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"s"}],"encrypted_content":"enc"}`
		call      = `{"type":"function_call","id":"fc_1","call_id":"c1","name":"f","arguments":"{}"}`
		output    = `{"type":"function_call_output","call_id":"c1","output":"ok"}`
	)
	body := func(tools string, input ...string) map[string]any {
		var v map[string]any
		if err := decodeNumbers([]byte(`{"model":"m","tools":[`+tools+`],"input":[`+strings.Join(input, ",")+`]}`), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	// first 发第一轮（user1），上游回 reasoning 和 call，再按 finish 收尾（nil 为正常完成）。
	first := func(finish func(*continuation)) continuation {
		s, continued, miss := continuation{}.begin(body(``, user1), "conv")
		if continued || miss != nil {
			t.Fatalf("新连接不应续接、没有原因：%v %+v", continued, miss)
		}
		if finish != nil {
			finish(&s)
			return s
		}
		s.observe("response.completed", []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[`+reasoning+`,`+call+`]}}`))
		return s
	}
	if _, continued, miss := first(nil).begin(body(``, user1, reasoning, call, output), "conv"); !continued || miss != nil {
		t.Fatalf("原样回传应续接：%v %+v", continued, miss)
	}

	cases := []struct {
		name  string
		s     continuation
		body  map[string]any
		check func(m *contMiss) bool
	}{
		{"推理的摘要被去掉", first(nil), body(``, user1, strings.Replace(reasoning, `{"type":"summary_text","text":"s"}`, ``, 1), call, output),
			func(m *contMiss) bool {
				return m.reason == "历史条目不同" && m.index == 1 && m.output && m.previous == "reasoning" && m.current == "reasoning" &&
					strings.Join(m.fields, "；") == "summary（列表 1 项（summary_text） → 列表 0 项）"
			}},
		{"密文换了", first(nil), body(``, user1, strings.Replace(reasoning, `"enc"`, `"enc2"`, 1), call, output),
			func(m *contMiss) bool {
				return m.index == 1 && strings.Join(m.fields, "；") == "encrypted_content（字符串 3 字节 → 字符串 4 字节）"
			}},
		{"带了宿主记下的工具结果", first(nil), body(``, user1, reasoning, strings.TrimSuffix(call, `}`)+`,"`+toolResultsField+
			`":{"executed_tool_calls":[{"name":"f","arguments":"{}","tool_result_metadata":{"ok":true}}]}}`, output),
			func(m *contMiss) bool {
				return m.index == 2 && m.previous == "function_call" && strings.Join(m.fields, "；") == toolResultsField+"（无 → 工具结果 1 条）"
			}},
		{"条目类型不同", first(nil), body(``, user1, user2, call, output),
			func(m *contMiss) bool {
				return m.index == 1 && m.previous == "reasoning" && m.current == "message" && m.fields == nil
			}},
		{"工具变了", first(nil), body(`{"type":"function","name":"g"}`, user1, reasoning, call, output),
			func(m *contMiss) bool { return m.reason == "请求设置变了" && m.property == "tools" }},
		{"历史变短", first(nil), body(``, user1, reasoning),
			func(m *contMiss) bool {
				return m.reason == "客户端的历史比上次短" && m.index == 2 && m.output && m.previous == "function_call" && m.count == 2 && m.previousCount == 3
			}},
		{"没有新增", first(nil), body(``, user1, reasoning, call),
			func(m *contMiss) bool { return m.reason == "没有新增的条目" }},
		{"上一次没完成", first(func(s *continuation) {
			s.observe("response.incomplete", []byte(`{"type":"response.incomplete"}`))
			s.observe("response.completed", []byte(`{"type":"response.completed","response":{"id":"resp_1","output":[]}}`))
		}), body(``, user1, reasoning, call, output),
			func(m *contMiss) bool { return m.reason == "上一次的输出没有记全" }},
	}
	for _, c := range cases {
		_, continued, miss := c.s.begin(c.body, "conv")
		if continued || miss == nil || !c.check(miss) {
			t.Errorf("%s：%v %+v", c.name, continued, miss)
		}
		if miss != nil && len(miss.attrs())%2 != 0 {
			t.Errorf("%s：日志键值不成对", c.name)
		}
	}
}
