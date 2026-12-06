package kiro

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Kiro 事件 → Anthropic Messages（未实抓核对）。
//
// 事件：assistantResponseEvent（正文）、reasoningContentEvent（思考文字、签名、redacted）、toolUseEvent（工具调用，
// 参数分片，stop 为真时结束）、meteringEvent（本次消耗的 credit）、contextUsageEvent（上下文占用百分比）、
// metadataEvent（tokenUsage、stopReason）；error、exception 帧是流内错误。

// Usage 是一次生成的用量。
type Usage struct {
	InputTokens      int64 // 不含缓存读写的输入
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Estimated 为真表示上游没报 token 用量，是本地估算（输入可能来自上下文占用百分比）。
	Estimated bool
	// Credits 是上游计量的消耗（meteringEvent 累加），Kiro 真实的计费口径。
	Credits float64
	// ContextPercent 是 contextUsageEvent 的原始百分比：生成结束后整段上下文（Kiro 注入的系统提示、本轮输入和输出）
	// 占模型窗口的比例；没收到时为 0。
	ContextPercent float64
	// SystemTokens 是从输入里扣掉的 Kiro 系统提示（见 Request.SetSystemOverhead），没扣时为 0。
	SystemTokens int64
	// InputEstimate 是本地估算的输入（Request.InputEstimate），只在输入按上下文占用折算时给，没用时为 0。
	// 和折算出的输入对照用：Kiro 只返回思考的摘要（不要思考时也会思考、不返回），没返回的思考在占用里、被算进了输入。
	InputEstimate int64
	// CacheWrite1hTokens 是 CacheWriteTokens 里 1 小时档的部分。
	CacheWrite1hTokens int64
	// CacheSimulated 为真表示缓存读写是模拟的（见 Request.SetCacheShares），不是上游报的。
	CacheSimulated bool
	// WebSearches 是联网搜索的次数（见 Client.WebSearch），回给客户端的 server_tool_use.web_search_requests。
	WebSearches int64
	// StopReason 是回给客户端的 stop_reason（end_turn、tool_use、max_tokens、refusal、model_context_window_exceeded）；
	// UpstreamStopReason 是 Kiro metadataEvent 的原始 stopReason（如 END_TURN、CONTENT_FILTERED），没给时为空。
	StopReason         string
	UpstreamStopReason string
}

// upstreamStopMax 是记下的上游原始结束原因的最大长度，防止异常的长值进用量记录。
const upstreamStopMax = 64

// block 是一个输出内容块。
type block struct {
	kind      string // text、thinking、redacted_thinking、tool_use
	index     int
	text      strings.Builder // text 的正文、thinking 的思考文字
	signature string
	data      string // redacted_thinking
	id, name  string // tool_use
	input     strings.Builder
	closed    bool
}

// assembler 消化 Kiro 事件，产出 Messages 的流式事件（emit 非空时）并攒出完整消息。
type assembler struct {
	req   *Request
	msgID string
	emit  func(name string, data any) // 流式时写 SSE；非流式为 nil

	started  bool
	blocks   []*block
	open     *block
	tools    map[string]*block // toolUseId → 块
	sawTool  bool
	stop     string // 已确定的结束原因（refusal、max_tokens 等）
	native   string // metadataEvent.stopReason
	tokens   *tokenUsage
	ctxPct   float64
	ctxInput int
	ctxFull  bool
	credits  float64
	firstAt  time.Time
	err      *StreamError
}

type tokenUsage struct {
	UncachedInputTokens   int64 `json:"uncachedInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	CacheReadInputTokens  int64 `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
}

func newAssembler(req *Request, emit func(string, any)) *assembler {
	return &assembler{req: req, msgID: NewMessageID(), emit: emit, tools: map[string]*block{}}
}

// handle 处理一帧。返回 false 表示遇到错误帧（a.err 已设），流应结束。
func (a *assembler) handle(f frame) bool {
	switch f.messageType() {
	case "error":
		raw := f.payload
		if len(raw) == 0 {
			raw, _ = json.Marshal(map[string]string{"reason": f.headers[":error-code"], "message": f.headers[":error-message"]})
		}
		a.err = &StreamError{UpstreamError: ClassifyError(http.StatusBadGateway, nil, raw, time.Now())}
		return false
	case "exception":
		typ := f.headers[":exception-type"]
		if typ == "ContentLengthExceededException" {
			a.setStop("max_tokens") // 输出到了上限，不是错误
			return true
		}
		h := http.Header{}
		h.Set("X-Amzn-Errortype", typ)
		a.err = &StreamError{UpstreamError: ClassifyError(streamErrorStatus(typ), h, f.payload, time.Now())}
		return false
	}
	switch f.eventType() {
	case "assistantResponseEvent":
		var e struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.Content != "" {
			a.textDelta(e.Content)
		}
	case "reasoningContentEvent":
		var e struct {
			Text            string `json:"text"`
			Signature       string `json:"signature"`
			RedactedContent string `json:"redactedContent"`
		}
		if json.Unmarshal(f.payload, &e) != nil {
			return true
		}
		if !a.req.Thinking {
			// 客户端没要思考：思考文字当正文，签名和 redacted 内容不输出。
			if e.Text != "" {
				a.textDelta(e.Text)
			}
			return true
		}
		if e.Text != "" {
			a.thinkingDelta(e.Text)
		}
		if e.Signature != "" {
			a.signature(e.Signature)
		}
		if e.RedactedContent != "" {
			a.redacted(e.RedactedContent)
		}
	case "toolUseEvent":
		var e struct {
			Name      string `json:"name"`
			ToolUseID string `json:"toolUseId"`
			Input     string `json:"input"`
			Stop      bool   `json:"stop"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.ToolUseID != "" {
			a.toolUse(e.ToolUseID, e.Name, e.Input, e.Stop)
		}
	case "meteringEvent":
		var e struct {
			Usage float64 `json:"usage"`
		}
		if json.Unmarshal(f.payload, &e) == nil && e.Usage > 0 {
			a.credits += e.Usage
		}
	case "contextUsageEvent":
		var e struct {
			Percentage float64 `json:"contextUsagePercentage"`
		}
		if json.Unmarshal(f.payload, &e) == nil {
			window := a.req.contextWindow
			if window <= 0 {
				window = 200_000
			}
			a.ctxPct = e.Percentage
			a.ctxInput = int(e.Percentage * float64(window) / 100)
			a.ctxFull = e.Percentage >= 100
		}
	case "metadataEvent":
		var e struct {
			TokenUsage *tokenUsage `json:"tokenUsage"`
			StopReason string      `json:"stopReason"`
		}
		if json.Unmarshal(f.payload, &e) != nil {
			return true
		}
		if e.TokenUsage != nil {
			a.tokens = e.TokenUsage // 最终快照，取最后一份，不累加
		}
		if e.StopReason != "" {
			a.native = e.StopReason
			if strings.EqualFold(e.StopReason, "CONTENT_FILTERED") {
				a.setStop("refusal")
			}
		}
	}
	return true
}

// setStop 记下结束原因；拒答一旦确定不再被覆盖。
func (a *assembler) setStop(reason string) {
	if a.stop != "refusal" {
		a.stop = reason
	}
}

func (a *assembler) start() {
	if a.started {
		return
	}
	a.started = true
	a.firstAt = time.Now()
	a.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": a.msgID, "type": "message", "role": "assistant", "model": a.req.clientModel,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": a.startUsage(),
		},
	})
}

// startUsage 是 message_start 里的用量：输入是本地估算（模拟了提示缓存时按占比拆开），输出先写 1，结束时
// message_delta 给出准确的数。
func (a *assembler) startUsage() map[string]any {
	u := Usage{InputTokens: int64(a.req.InputEstimate), OutputTokens: 1}
	if s := a.req.cacheShares; s.simulated() {
		u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = s.split(u.InputTokens)
	}
	return usageJSON(u)
}

func (a *assembler) send(name string, data any) {
	if a.emit != nil {
		a.emit(name, data)
	}
}

// openBlock 关掉当前块，开一个新块。
func (a *assembler) openBlock(b *block, start map[string]any) {
	a.start()
	a.closeOpen()
	b.index = len(a.blocks)
	a.blocks = append(a.blocks, b)
	a.open = b
	a.send("content_block_start", map[string]any{"type": "content_block_start", "index": b.index, "content_block": start})
}

func (a *assembler) closeOpen() {
	if a.open != nil {
		a.closeBlock(a.open)
	}
}

func (a *assembler) closeBlock(b *block) {
	if b.closed {
		return
	}
	b.closed = true
	if a.open == b {
		a.open = nil
	}
	a.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": b.index})
}

func (a *assembler) delta(b *block, d map[string]any) {
	a.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": b.index, "delta": d})
}

func (a *assembler) textDelta(s string) {
	if a.open == nil || a.open.kind != "text" {
		a.openBlock(&block{kind: "text"}, map[string]any{"type": "text", "text": ""})
	}
	a.open.text.WriteString(s)
	a.delta(a.open, map[string]any{"type": "text_delta", "text": s})
}

func (a *assembler) thinkingDelta(s string) {
	if a.open == nil || a.open.kind != "thinking" || a.open.signature != "" {
		a.openBlock(&block{kind: "thinking"}, map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	a.open.text.WriteString(s)
	if !a.req.omitThinking { // 不带思考文字时只记下（估算输出、交给 thinkingSink），不发给客户端
		a.delta(a.open, map[string]any{"type": "thinking_delta", "thinking": s})
	}
}

func (a *assembler) signature(sig string) {
	if a.open == nil || a.open.kind != "thinking" {
		a.openBlock(&block{kind: "thinking"}, map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	a.open.signature += sig
	a.delta(a.open, map[string]any{"type": "signature_delta", "signature": sig})
}

func (a *assembler) redacted(data string) {
	b := &block{kind: "redacted_thinking", data: data}
	a.openBlock(b, map[string]any{"type": "redacted_thinking", "data": data})
	a.closeBlock(b)
}

func (a *assembler) toolUse(id, name, input string, stop bool) {
	a.sawTool = true
	b := a.tools[id]
	if b == nil {
		if orig, ok := a.req.toolNames[name]; ok {
			name = orig
		}
		b = &block{kind: "tool_use", id: id, name: name}
		a.tools[id] = b
		a.openBlock(b, map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}})
	}
	if input != "" && !b.closed {
		b.input.WriteString(input)
		a.delta(b, map[string]any{"type": "input_json_delta", "partial_json": input})
	}
	if stop {
		a.closeBlock(b)
	}
}

// finish 在流正常结束时调用：关掉还开着的块，定结束原因和用量，发 message_delta、message_stop。
func (a *assembler) finish() Usage {
	a.start()
	a.closeOpen()
	if a.req.omitThinking && a.req.thinkingSink != nil {
		for _, b := range a.blocks {
			if b.kind == "thinking" && b.signature != "" && b.text.Len() > 0 {
				a.req.thinkingSink(b.signature, b.text.String())
			}
		}
	}
	usage := a.usage()
	usage.StopReason = a.stopReason()
	if usage.UpstreamStopReason = a.native; len(a.native) > upstreamStopMax {
		usage.UpstreamStopReason = a.native[:upstreamStopMax]
	}
	a.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": usage.StopReason, "stop_sequence": nil},
		"usage": usageJSON(usage),
	})
	a.send("message_stop", map[string]any{"type": "message_stop"})
	return usage
}

func (a *assembler) stopReason() string {
	switch strings.ToUpper(a.native) {
	case "MAX_TOKENS":
		a.setStop("max_tokens")
	case "MODEL_CONTEXT_WINDOW_EXCEEDED":
		a.setStop("model_context_window_exceeded")
	case "":
		if a.ctxFull && a.stop == "" {
			a.setStop("model_context_window_exceeded")
		}
	}
	switch {
	case a.stop != "":
		return a.stop
	case a.sawTool:
		return "tool_use"
	}
	return "end_turn"
}

func (a *assembler) usage() Usage {
	u := Usage{Credits: a.credits, ContextPercent: a.ctxPct}
	if t := a.tokens; t != nil {
		u.InputTokens = max(t.UncachedInputTokens, 0)
		u.OutputTokens = max(t.OutputTokens, 0)
		u.CacheReadTokens = max(t.CacheReadInputTokens, 0)
		u.CacheWriteTokens = max(t.CacheWriteInputTokens, 0)
		return u
	}
	u.Estimated = true
	var out strings.Builder
	for _, b := range a.blocks {
		out.WriteString(b.text.String())
		out.WriteString(b.input.String())
	}
	u.OutputTokens = int64(estimateTokens(out.String()))
	u.InputTokens = int64(a.req.InputEstimate)
	if a.ctxInput > 0 {
		// 上下文占用含本轮输出，扣掉才是输入，否则输出算了两遍（2026-12-02 实测：输出变长时
		// 占用涨的量和输出相当，和模型窗口大小无关）。
		in := max(int64(a.ctxInput)-u.OutputTokens, 0)
		// 占用里还有 Kiro 自带的系统提示，客户端没发，官方 API 也不算；设了就扣掉（最多扣到 0）。
		u.SystemTokens = min(int64(a.req.systemOverhead), in)
		u.InputTokens = in - u.SystemTokens
		u.InputEstimate = int64(a.req.InputEstimate)
	}
	if s := a.req.cacheShares; s.simulated() {
		u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens = s.split(u.InputTokens)
		u.CacheSimulated = true
	}
	if a.req.usageAdjust != nil {
		a.req.usageAdjust(&u)
	}
	return u
}

func usageJSON(u Usage) map[string]any {
	m := map[string]any{
		"input_tokens":                u.InputTokens,
		"output_tokens":               u.OutputTokens,
		"cache_read_input_tokens":     u.CacheReadTokens,
		"cache_creation_input_tokens": u.CacheWriteTokens,
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": u.CacheWriteTokens - u.CacheWrite1hTokens,
			"ephemeral_1h_input_tokens": u.CacheWrite1hTokens,
		},
	}
	if u.WebSearches > 0 {
		m["server_tool_use"] = map[string]any{"web_search_requests": u.WebSearches}
	}
	return m
}

// message 拼出非流式的完整消息。
func (a *assembler) message(u Usage) map[string]any {
	content := make([]any, 0, len(a.blocks))
	for _, b := range a.blocks {
		switch b.kind {
		case "text":
			content = append(content, map[string]any{"type": "text", "text": b.text.String()})
		case "thinking":
			text := b.text.String()
			if a.req.omitThinking {
				text = ""
			}
			content = append(content, map[string]any{"type": "thinking", "thinking": text, "signature": b.signature})
		case "redacted_thinking":
			content = append(content, map[string]any{"type": "redacted_thinking", "data": b.data})
		case "tool_use":
			var input any = map[string]any{}
			if s := strings.TrimSpace(b.input.String()); s != "" {
				if err := json.Unmarshal([]byte(s), &input); err != nil {
					input = map[string]any{}
				}
			}
			content = append(content, map[string]any{"type": "tool_use", "id": b.id, "name": b.name, "input": input})
		}
	}
	return map[string]any{
		"id": a.msgID, "type": "message", "role": "assistant", "model": a.req.clientModel,
		"content": content, "stop_reason": a.stopReason(), "stop_sequence": nil, "usage": usageJSON(u),
	}
}

// sseEvent 把一个事件写成 SSE。
func sseEvent(buf *bytes.Buffer, name string, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte(`{}`)
	}
	fmt.Fprintf(buf, "event: %s\ndata: %s\n\n", name, raw)
}

// NewMessageID 生成消息 id：msg_01 加 22 位 base58，和 Anthropic 的形态一致。
func NewMessageID() string { return "msg_01" + randomBase58(22) }

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func randomBase58(n int) string {
	b := make([]byte, n)
	limit := big.NewInt(int64(len(base58Alphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err) // crypto/rand 不会失败
		}
		b[i] = base58Alphabet[v.Int64()]
	}
	return string(b)
}
