package upstream

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		typ := e[strings.Index(e, `"type":"`)+8:]
		typ = typ[:strings.Index(typ, `"`)]
		b.WriteString("event: " + typ + "\ndata: " + e + "\n\n")
	}
	return b.String()
}

func newTestStream(body string) *Stream {
	classify := func(data []byte) Failure {
		return NewFailure(http.StatusTooManyRequests, KindRateLimit, "slow down", data)
	}
	return NewStream(io.NopCloser(strings.NewReader(body)), time.Now(), classify)
}

const (
	evCreated   = `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`
	evDelta     = `{"type":"response.output_text.delta","delta":"Hi"}`
	evCompleted = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":30,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":5},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":3}}}}`
)

// 正常的流：事件原样交出，读完后有用量、最终响应和第一个输出的时间。
func TestStreamCompleted(t *testing.T) {
	body := sse(evCreated, evDelta, evCompleted)
	s := newTestStream(body)
	out, err := io.ReadAll(s)
	if err != nil || string(out) != body {
		t.Fatalf("read: %v\n%s", err, out)
	}
	u := s.Usage()
	if u == nil || u.InputTokens != 30 || u.CachedTokens != 20 || u.CacheWriteTokens == nil || *u.CacheWriteTokens != 5 ||
		u.OutputTokens != 7 || u.ReasoningTokens != 3 || u.Status != "completed" {
		t.Fatalf("usage: %+v", u)
	}
	if !strings.Contains(string(s.Final()), `"id":"resp_1"`) || s.FirstTokenAt().IsZero() || s.ReadErr() != nil || s.Failure() != nil {
		t.Fatalf("final=%s first=%v readErr=%v failure=%v", s.Final(), s.FirstTokenAt(), s.ReadErr(), s.Failure())
	}
}

// 用量的细项：写缓存里的长留存（12 小时档）；联网搜索只数动作是搜索的，输出项以 output_item.done 交出的为准
// （最终响应里的 output 不重复数），没有时数最终响应的 output；上游删掉的推理按原因计数。
func TestStreamUsageDetails(t *testing.T) {
	search := func(i int, action string) string {
		return `{"type":"response.output_item.done","output_index":` + string(rune('0'+i)) +
			`,"item":{"type":"web_search_call","status":"completed","action":{"type":"` + action + `"}}}`
	}
	done := `{"type":"response.completed","response":{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}}],"usage":{"input_tokens":30,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":9,"cache_write_tokens_details":{"ttl_30m_tokens":5,"ttl_12h_tokens":4}},"output_tokens":7}}}`
	s := newTestStream(sse(evCreated, search(0, "search"), search(1, "open_page"), search(2, "search"), search(3, "find_in_page"), done))
	if _, err := io.ReadAll(s); err != nil {
		t.Fatal(err)
	}
	u := s.Usage()
	if u.CacheWriteTokens == nil || *u.CacheWriteTokens != 9 || u.CacheWriteLongTokens == nil || *u.CacheWriteLongTokens != 4 ||
		u.WebSearchCalls != 2 {
		t.Fatalf("usage: %+v", u)
	}
	s = newTestStream(sse(evCreated, done))
	if _, err := io.ReadAll(s); err != nil {
		t.Fatal(err)
	}
	if u := s.Usage(); u.WebSearchCalls != 1 {
		t.Fatalf("web searches from final output: %+v", u)
	}
	s = newTestStream(sse(evCreated, evCompleted))
	if _, err := io.ReadAll(s); err != nil {
		t.Fatal(err)
	}
	if u := s.Usage(); u.CacheWriteLongTokens != nil || u.WebSearchCalls != 0 || u.ReasoningRemoved != nil {
		t.Fatalf("no details: %+v", u)
	}

	// 被删掉的推理按原因计数，别的变换不算。
	removed := `{"type":"response.completed","response":{"status":"completed","input_transformations":[` +
		`{"type":"reasoning","action":"removed","reason":"model_mismatch"},{"type":"reasoning","action":"removed","reason":"model_mismatch"},` +
		`{"type":"reasoning","action":"removed"},{"type":"reasoning","action":"kept","reason":"x"},{"type":"message","action":"removed","reason":"y"}],` +
		`"usage":{"input_tokens":3,"output_tokens":1}}}`
	s = newTestStream(sse(evCreated, removed))
	if _, err := io.ReadAll(s); err != nil {
		t.Fatal(err)
	}
	if u := s.Usage(); len(u.ReasoningRemoved) != 2 || u.ReasoningRemoved["model_mismatch"] != 2 || u.ReasoningRemoved["unknown"] != 1 {
		t.Fatalf("reasoning removed: %+v", u.ReasoningRemoved)
	}
}

// 改写钩子：返回非 nil 的事件按新的 data 重新编码，返回 nil 的原样交出，返回空的不交出；用量照常取。
func TestStreamRewrite(t *testing.T) {
	evMeta := `{"type":"response.metadata","headers":{"secret":"x"}}`
	s := newTestStream(sse(evCreated, evMeta, evCompleted))
	s.SetRewrite(func(typ string, data []byte) []byte {
		if typ != "response.metadata" {
			return nil
		}
		return []byte(`{"type":"response.metadata","headers":{}}`)
	})
	out, err := io.ReadAll(s)
	want := sse(evCreated, `{"type":"response.metadata","headers":{}}`, evCompleted)
	if err != nil || string(out) != want {
		t.Fatalf("read: %v\n%s", err, out)
	}
	if s.Usage() == nil {
		t.Fatal("没取到用量")
	}

	// 返回空的不交出这个事件，用量照常取。
	s = newTestStream(sse(evCreated, evMeta, evCompleted))
	s.SetRewrite(func(typ string, data []byte) []byte {
		if typ == "response.metadata" {
			return []byte{}
		}
		return nil
	})
	out, err = io.ReadAll(s)
	if err != nil || string(out) != sse(evCreated, evCompleted) || s.Usage() == nil {
		t.Fatalf("丢掉事件：%v\n%s", err, out)
	}
}

// 非流式：读完整个流，返回最终的响应对象。最后一个事件没有空行结尾也能认出。
func TestCollect(t *testing.T) {
	body := strings.TrimSuffix(sse(evCreated, evCompleted), "\n\n")
	final, err := Collect(newTestStream(body))
	if err != nil || !strings.Contains(string(final), `"status":"completed"`) {
		t.Fatalf("collect: %v %s", err, final)
	}
}

// response.completed 里的 output 是空的（Codex 这样）：用 output_item.done 交出的项按 output_index 补上；
// output 不空时原样返回。
func TestCollectFillsOutputFromItems(t *testing.T) {
	itemMsg := `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1"}}`
	itemRs := `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`
	empty := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`
	final, err := Collect(newTestStream(sse(evCreated, itemMsg, itemRs, empty)))
	if err != nil || !strings.Contains(string(final), `"output":[{"type":"reasoning","id":"rs_1"},{"type":"message","id":"msg_1"}]`) ||
		!strings.Contains(string(final), `"id":"resp_1"`) {
		t.Fatalf("collect: %v %s", err, final)
	}
	full := `{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"message","id":"msg_9"}]}}`
	final, err = Collect(newTestStream(sse(evCreated, itemMsg, full)))
	if err != nil || string(final) != `{"id":"resp_1","output":[{"type":"message","id":"msg_9"}]}` {
		t.Fatalf("collect full: %v %s", err, final)
	}
}

// 错误事件：先交出之前的事件，再返回适配分好类的 StreamError，错误事件本身不交出。
func TestStreamErrorEvent(t *testing.T) {
	errEv := `{"type":"error","code":"rate_limit_exceeded","message":"slow down"}`
	s := newTestStream(sse(evCreated, evDelta, errEv))
	out, err := io.ReadAll(s)
	var se *StreamError
	if !errors.As(err, &se) || se.Kind != KindRateLimit || string(out) != sse(evCreated, evDelta) {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if s.Failure() == nil || s.ReadErr() != nil {
		t.Fatalf("failure=%v readErr=%v", s.Failure(), s.ReadErr())
	}
	if _, err := Collect(newTestStream(sse(evCreated, errEv))); !errors.As(err, &se) {
		t.Fatalf("collect: %v", err)
	}
}

// 流在 response.completed 之前结束：回复不完整。
func TestStreamIncomplete(t *testing.T) {
	s := newTestStream(sse(evCreated, evDelta))
	if _, err := io.ReadAll(s); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("read: %v", err)
	}
	if !errors.Is(s.ReadErr(), ErrIncomplete) || s.Usage() != nil {
		t.Fatalf("readErr=%v usage=%v", s.ReadErr(), s.Usage())
	}
	if _, err := Collect(newTestStream(sse(evCreated))); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("collect: %v", err)
	}
}

// response.incomplete 也算结束，带上没完成的原因。
func TestStreamResponseIncomplete(t *testing.T) {
	ev := `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":9}}}`
	s := newTestStream(sse(evCreated, ev))
	if _, err := io.ReadAll(s); err != nil {
		t.Fatalf("read: %v", err)
	}
	// 没报写缓存时为 nil（记录里留空），和报了 0 区分开。
	if u := s.Usage(); u == nil || u.Status != "incomplete" || u.IncompleteReason != "max_output_tokens" || u.OutputTokens != 9 ||
		u.CacheWriteTokens != nil {
		t.Fatalf("usage: %+v", u)
	}
}
