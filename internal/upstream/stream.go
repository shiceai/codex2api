package upstream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Usage 是一次生成的用量，取自 Responses 的 response.completed（或 response.incomplete）事件；生图、改图的取自
// Images 响应的 usage（见 ImageUsage）。
type Usage struct {
	InputTokens     int64 // 全部输入，含读缓存和写缓存
	CachedTokens    int64 // 输入里读缓存的部分
	OutputTokens    int64 // 全部输出，含思考
	ReasoningTokens int64 // 输出里思考的部分
	// CacheWriteTokens 是输入里写缓存的部分（和读缓存不重叠），上游没报时为 nil。
	CacheWriteTokens *int64
	// CacheWriteLongTokens 是写缓存里按长留存写入的部分（Responses 的 ttl_12h_tokens），上游没报时为 nil。
	CacheWriteLongTokens *int64
	// ImageTokens 是输入里图片的部分（含在 InputTokens 里），只有生图、改图报（见 ImageUsage）；输出全是图片。
	ImageTokens int64
	// WebSearchCalls 是回复里联网搜索的次数：输出项里动作是搜索（search）的 web_search_call，打开网页、页内查找不算
	// （官方按搜索次数收费）。
	WebSearchCalls int64
	// Status 是响应的结束状态（completed、incomplete），IncompleteReason 是没完成的原因（如 max_output_tokens）。
	Status           string
	IncompleteReason string
	// ReasoningRemoved 是上游从输入里删掉的推理条目数，按原因（如 model_mismatch，没写原因的是 unknown）：上游用不了
	// 客户端回放的推理（换了模型、换了账号等）时不报错，删掉后接着生成，在响应的 input_transformations 里写明。
	// 没删时为 nil。
	ReasoningRemoved map[string]int64
}

// ErrIncomplete 表示事件流在 response.completed 之前就结束了：上游没报错，但回复不完整。
var ErrIncomplete = errors.New("upstream stream ended before the response completed")

// Stream 读 Responses 的事件流（SSE），按完整的事件交出原文，顺带记下读上游的节奏、第一个输出的时间和用量。
// 遇到错误事件（error、response.failed）时先交出之前的事件，再返回 *StreamError（由适配的 classify 分类），
// 之后的读取都返回它；流在 response.completed 之前结束时返回 ErrIncomplete。
//
// Read、Close 和取结果的方法在同一个协程里用；LastRead 可以在别的协程里读（空闲检查）。
type Stream struct {
	src      io.ReadCloser
	br       *bufio.Reader
	classify func(data []byte) Failure
	rewrite  func(typ string, data []byte) []byte
	out      bytes.Buffer
	err      error
	done     bool // 收到了 response.completed 或 response.incomplete
	usage    *Usage
	final    json.RawMessage
	// items 是 response.output_item.done 交出的输出项（按 output_index）：有的上游（如 Codex）只在这些事件里给
	// 输出项，response.completed 里的 output 是空的，Final 用它们补上。
	items    map[int]json.RawMessage
	firstAt  time.Time
	lastRead atomic.Int64
	maxGap   atomic.Int64
}

// NewStream 包住上游的事件流。headerAt 是收到响应头的时间（读取节奏从它算起），classify 给错误事件分类，
// 参数是事件的 data（JSON）。
func NewStream(src io.ReadCloser, headerAt time.Time, classify func(data []byte) Failure) *Stream {
	s := &Stream{src: src, classify: classify}
	s.lastRead.Store(headerAt.UnixNano())
	s.br = bufio.NewReaderSize(readFunc(s.readSrc), 64<<10)
	return s
}

// SetRewrite 设置改写事件的钩子（适配用，如去掉事件里不该交给客户端的字段）：f 收到事件类型和 data，返回 nil 时
// 原样交出，返回空的（非 nil）时不交出这个事件，否则用返回的 data（单行 JSON）重新编码这个事件。不交出的事件照样
// 记用量、结果等。错误事件不经过它。在第一次读之前设置。
func (s *Stream) SetRewrite(f func(typ string, data []byte) []byte) { s.rewrite = f }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// readSrc 从上游读，记下读到数据（和读到头）的时间，以及两次之间的最长间隔。
func (s *Stream) readSrc(p []byte) (int, error) {
	n, err := s.src.Read(p)
	if n > 0 || err != nil {
		now := time.Now().UnixNano()
		if gap := now - s.lastRead.Swap(now); gap > s.maxGap.Load() {
			s.maxGap.Store(gap)
		}
	}
	return n, err
}

func (s *Stream) Read(p []byte) (int, error) {
	for s.out.Len() == 0 && s.err == nil {
		s.next()
	}
	if s.out.Len() > 0 {
		return s.out.Read(p)
	}
	return 0, s.err
}

// next 读一个完整的事件（到空行为止）并处理。
func (s *Stream) next() {
	var raw bytes.Buffer
	var event string
	var data [][]byte
	for {
		line, err := s.br.ReadBytes('\n')
		raw.Write(line)
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case len(trimmed) == 0 && len(line) > 0:
			if raw.Len() > len(line) { // 空行结束一个事件；开头的空行跳过
				s.handle(raw.Bytes(), event, bytes.Join(data, []byte("\n")))
				return
			}
			raw.Reset()
		case bytes.HasPrefix(trimmed, []byte("event:")):
			event = strings.TrimSpace(string(trimmed[len("event:"):]))
		case bytes.HasPrefix(trimmed, []byte("data:")):
			data = append(data, bytes.TrimPrefix(trimmed[len("data:"):], []byte(" ")))
		}
		if err != nil {
			if raw.Len() > 0 && len(bytes.TrimSpace(raw.Bytes())) > 0 {
				// 最后一个事件没有空行结尾：补上再交出。
				raw.WriteString("\n\n")
				s.handle(raw.Bytes(), event, bytes.Join(data, []byte("\n")))
			}
			switch {
			case s.err != nil:
			case !errors.Is(err, io.EOF):
				s.err = err
			case !s.done:
				s.err = ErrIncomplete
			default:
				s.err = io.EOF
			}
			return
		}
	}
}

// handle 处理一个事件：错误事件转成 StreamError（不交出原文），其余原样交出（设了改写钩子时按它改写），顺带取
// 用量和第一个输出的时间。
func (s *Stream) handle(raw []byte, event string, data []byte) {
	var head struct {
		Type        string          `json:"type"`
		Response    json.RawMessage `json:"response"`
		OutputIndex *int            `json:"output_index"`
		Item        json.RawMessage `json:"item"`
	}
	_ = json.Unmarshal(data, &head)
	typ := head.Type
	if typ == "" {
		typ = event
	}
	switch {
	case typ == "error", typ == "response.failed":
		f := s.classify(data)
		s.err = &StreamError{Failure: f}
		return
	case typ == "response.completed", typ == "response.incomplete":
		s.done = true
		s.final = head.Response
		s.usage = parseUsage(head.Response)
		s.usage.WebSearchCalls = s.webSearches()
	case typ == "response.output_item.done":
		if len(head.Item) > 0 {
			if s.items == nil {
				s.items = map[int]json.RawMessage{}
			}
			i := len(s.items)
			if head.OutputIndex != nil {
				i = *head.OutputIndex
			}
			s.items[i] = head.Item
		}
	case s.firstAt.IsZero() && strings.HasSuffix(typ, ".delta"):
		s.firstAt = time.Now()
	}
	if s.rewrite != nil {
		if d := s.rewrite(typ, data); d != nil {
			if len(d) == 0 {
				return
			}
			raw = encodeEvent(event, d)
		}
	}
	s.out.Write(raw)
}

// encodeEvent 把一个事件编码成 SSE：有事件名时先写 event 行，data 是单行 JSON。
func encodeEvent(event string, data []byte) []byte {
	var b bytes.Buffer
	if event != "" {
		b.WriteString("event: " + event + "\n")
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// parseUsage 取 Responses 响应对象里的用量、结束状态和被删掉的推理（input_transformations 里 type 是 reasoning、
// action 是 removed 的条目，照官方 CLI 的读法；真号换模型回放时见过 model_mismatch）。
func parseUsage(resp json.RawMessage) *Usage {
	var v struct {
		Status               string `json:"status"`
		InputTransformations []struct {
			Type   string `json:"type"`
			Action string `json:"action"`
			Reason string `json:"reason"`
		} `json:"input_transformations"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *struct {
			InputTokens        int64 `json:"input_tokens"`
			InputTokensDetails *struct {
				CachedTokens            int64  `json:"cached_tokens"`
				CacheWriteTokens        *int64 `json:"cache_write_tokens"`
				CacheWriteTokensDetails *struct {
					TTL12h *int64 `json:"ttl_12h_tokens"`
				} `json:"cache_write_tokens_details"`
			} `json:"input_tokens_details"`
			OutputTokens        int64 `json:"output_tokens"`
			OutputTokensDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(resp, &v)
	u := &Usage{Status: v.Status}
	if v.IncompleteDetails != nil {
		u.IncompleteReason = v.IncompleteDetails.Reason
	}
	for _, t := range v.InputTransformations {
		if t.Type != "reasoning" || t.Action != "removed" {
			continue
		}
		reason := t.Reason
		if reason == "" || len(reason) > 64 {
			reason = "unknown"
		}
		if u.ReasoningRemoved == nil {
			u.ReasoningRemoved = map[string]int64{}
		}
		u.ReasoningRemoved[reason]++
	}
	if v.Usage != nil {
		u.InputTokens, u.OutputTokens = v.Usage.InputTokens, v.Usage.OutputTokens
		if v.Usage.InputTokensDetails != nil {
			u.CachedTokens = v.Usage.InputTokensDetails.CachedTokens
			u.CacheWriteTokens = v.Usage.InputTokensDetails.CacheWriteTokens
			if d := v.Usage.InputTokensDetails.CacheWriteTokensDetails; d != nil && u.CacheWriteTokens != nil {
				u.CacheWriteLongTokens = d.TTL12h
			}
		}
		if v.Usage.OutputTokensDetails != nil {
			u.ReasoningTokens = v.Usage.OutputTokensDetails.ReasoningTokens
		}
	}
	return u
}

// webSearches 数输出项里的联网搜索：有 response.output_item.done 交出的输出项时数它们，否则数最终响应的 output。
func (s *Stream) webSearches() int64 {
	items := make([]json.RawMessage, 0, len(s.items))
	for _, it := range s.items {
		items = append(items, it)
	}
	if len(items) == 0 {
		var v struct {
			Output []json.RawMessage `json:"output"`
		}
		_ = json.Unmarshal(s.final, &v)
		items = v.Output
	}
	var n int64
	for _, raw := range items {
		var it struct {
			Type   string `json:"type"`
			Action struct {
				Type string `json:"type"`
			} `json:"action"`
		}
		if json.Unmarshal(raw, &it) == nil && it.Type == "web_search_call" && it.Action.Type == "search" {
			n++
		}
	}
	return n
}

// Close 关闭上游的响应体。
func (s *Stream) Close() error { return s.src.Close() }

// Usage 返回用量：收到 response.completed（或 response.incomplete）之后才有，之前为 nil。
func (s *Stream) Usage() *Usage { return s.usage }

// Final 返回 response.completed 里的响应对象（非流式回给客户端的就是它），还没收到时为 nil。里面的 output 是空的
// 时，用 response.output_item.done 交出的输出项按顺序补上。
func (s *Stream) Final() []byte {
	if s.final == nil || len(s.items) == 0 {
		return s.final
	}
	var resp map[string]json.RawMessage
	if json.Unmarshal(s.final, &resp) != nil {
		return s.final
	}
	var output []json.RawMessage
	if raw, ok := resp["output"]; ok && json.Unmarshal(raw, &output) == nil && len(output) > 0 {
		return s.final
	}
	idx := make([]int, 0, len(s.items))
	for i := range s.items {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	output = make([]json.RawMessage, 0, len(idx))
	for _, i := range idx {
		output = append(output, s.items[i])
	}
	resp["output"], _ = json.Marshal(output)
	patched, err := json.Marshal(resp)
	if err != nil {
		return s.final
	}
	return patched
}

// Failure 返回上游在流里推来的错误，没有时为 nil。
func (s *Stream) Failure() *StreamError {
	var se *StreamError
	if errors.As(s.err, &se) {
		return se
	}
	return nil
}

// ReadErr 返回读上游时的错误（连接断开、请求被取消、流不完整）；正常结束、上游推来错误事件（见 Failure）、
// 还没读到错误时为 nil。
func (s *Stream) ReadErr() error {
	if s.err == nil || errors.Is(s.err, io.EOF) || s.Failure() != nil {
		return nil
	}
	return s.err
}

// FirstTokenAt 返回第一个输出事件（*.delta）被读到的时间，还没有时为零值。
func (s *Stream) FirstTokenAt() time.Time { return s.firstAt }

// LastRead 返回最近一次从上游读到数据的时间（还没读过时是收到响应头的时间），可以在别的协程里调用。
func (s *Stream) LastRead() time.Time { return time.Unix(0, s.lastRead.Load()) }

// MaxGap 返回两次从上游读到数据之间的最长间隔（从收到响应头算起，含最后一次到流结束或断开）。
func (s *Stream) MaxGap() time.Duration { return time.Duration(s.maxGap.Load()) }

// Collect 读完整个事件流，返回最终的响应对象（非流式回给客户端的 JSON）。上游推来错误事件时返回 *StreamError，
// 读取失败或流不完整时返回对应的错误。
func Collect(s *Stream) ([]byte, error) {
	if _, err := io.Copy(io.Discard, s); err != nil {
		return nil, err
	}
	if s.final == nil {
		return nil, ErrIncomplete
	}
	return s.Final(), nil
}
