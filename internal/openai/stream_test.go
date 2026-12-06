package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// chunks 拆出写出的每个 data（[DONE] 原样）。
func chunks(t *testing.T, out string) []string {
	t.Helper()
	var list []string
	for _, ev := range strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n") {
		data, ok := strings.CutPrefix(ev, "data: ")
		if !ok {
			t.Fatalf("not a data event: %q", ev)
		}
		list = append(list, data)
	}
	return list
}

// 流式：role 块、思考、文字、工具调用（开头带 id 和名字，之后只有参数增量）、finish_reason、用量、[DONE]。
func TestStreamer(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, "my-model", true)
	for _, ev := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":999}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hmm."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tooluse_1","name":"f","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6,"cache_creation_input_tokens":0}}`,
		`{"type":"message_stop"}`,
	} {
		s.Chunk([]byte(ev))
	}
	s.Finish()
	s.Finish() // 重复调用不再输出
	list := chunks(t, buf.String())
	if n := len(list); n != 9 || list[n-1] != "[DONE]" {
		t.Fatalf("chunks = %d:\n%s", n, buf.String())
	}
	type chunk struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Delta        map[string]any `json:"delta"`
			FinishReason *string        `json:"finish_reason"`
		} `json:"choices"`
		Usage *Usage `json:"usage"`
	}
	var parsed []chunk
	for _, data := range list[:len(list)-1] {
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatal(err)
		}
		if c.Object != "chat.completion.chunk" || c.Model != "my-model" || c.ID == "" {
			t.Fatalf("chunk = %s", data)
		}
		parsed = append(parsed, c)
	}
	wantDeltas := []string{
		`{"content":"","role":"assistant"}`,
		`{"reasoning_content":"Hmm."}`,
		`{"content":"Hi"}`,
		`{"tool_calls":[{"function":{"arguments":"","name":"f"},"id":"tooluse_1","index":0,"type":"function"}]}`,
		`{"tool_calls":[{"function":{"arguments":"{\"a\":"},"index":0}]}`,
		`{"tool_calls":[{"function":{"arguments":"1}"},"index":0}]}`,
		`{}`,
	}
	for i, want := range wantDeltas {
		got, _ := json.Marshal(parsed[i].Choices[0].Delta)
		if string(got) != want {
			t.Errorf("chunk %d delta = %s, want %s", i, got, want)
		}
		if parsed[i].Usage != nil {
			t.Errorf("chunk %d usage should be null", i)
		}
	}
	if f := parsed[6].Choices[0].FinishReason; f == nil || *f != "tool_calls" {
		t.Fatalf("finish = %v", f)
	}
	last := parsed[7]
	if len(last.Choices) != 0 || last.Usage == nil || last.Usage.PromptTokens != 16 || last.Usage.CompletionTokens != 4 ||
		last.Usage.PromptTokensDetails.CachedTokens != 6 {
		t.Fatalf("usage chunk = %+v", last)
	}
}

// 没要用量时不带 usage 字段；出错时写错误块，之后不再输出。
func TestStreamerError(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, "m", false)
	s.Chunk([]byte(`{"type":"message_start"}`))
	s.Chunk([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`))
	s.Error(502, "upstream closed the stream")
	s.Finish()
	list := chunks(t, buf.String())
	if len(list) != 3 || strings.Contains(list[0], "usage") ||
		list[2] != `{"error":{"code":null,"message":"upstream closed the stream","param":null,"type":"server_error"}}` {
		t.Fatalf("out:\n%s", buf.String())
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("gone") }

// 写客户端失败后记下错误，不再写。
func TestStreamerWriteError(t *testing.T) {
	s := NewStreamer(failWriter{}, "m", false)
	s.Chunk([]byte(`{"type":"message_start"}`))
	if s.Err() == nil {
		t.Fatal("expected write error")
	}
}
