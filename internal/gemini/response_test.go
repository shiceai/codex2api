package gemini

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// 非流式：思考摘要是 thought part，签名挂在后面的第一个 part 上；redacted 思考的签名加前缀；用量含缓存读写。
func TestConvertResponse(t *testing.T) {
	req := &Request{Model: "claude-x"}
	raw := `{"content":[{"type":"thinking","thinking":"Hmm.","signature":"sig1"},{"type":"text","text":"Hi"},
		{"type":"redacted_thinking","data":"R"},{"type":"tool_use","id":"tooluse_1","name":"f","input":{"a": 1}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":6,"cache_creation_input_tokens":2}}`
	out, err := ConvertResponse([]byte(raw), req)
	if err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	cand := asJSON(t, r["candidates"])
	want := `[{"content":{"parts":[{"text":"Hmm.","thought":true},{"text":"Hi","thoughtSignature":"sig1"},` +
		`{"functionCall":{"args":{"a":1},"id":"tooluse_1","name":"f"},"thoughtSignature":"redacted:R"}],"role":"model"},"finishReason":"STOP","index":0}]`
	if cand != want {
		t.Fatalf("candidates = %s", cand)
	}
	if u := asJSON(t, r["usageMetadata"]); u != `{"cachedContentTokenCount":6,"candidatesTokenCount":4,"promptTokenCount":18,"totalTokenCount":22}` ||
		r["modelVersion"] != "claude-x" || len(r["responseId"].(string)) != 22 {
		t.Fatalf("response = %s", out)
	}

	// 只有签名的思考（客户端没要思考文字）、后面没有别的 part：补一个只带签名的空文字 part；到上限是 MAX_TOKENS。
	out, _ = ConvertResponse([]byte(`{"content":[{"type":"thinking","thinking":"","signature":"sig2"}],"stop_reason":"max_tokens","usage":{}}`), req)
	if got := asJSON(t, json.RawMessage(out)); !strings.Contains(got, `"parts":[{"text":"","thoughtSignature":"sig2"}]`) ||
		!strings.Contains(got, `"finishReason":"MAX_TOKENS"`) {
		t.Fatalf("response = %s", got)
	}
}

// streamChunks 拆出写出的每个 SSE 事件。
func streamChunks(t *testing.T, out string) []map[string]any {
	t.Helper()
	var list []map[string]any
	for _, block := range strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(block, "data: ")), &ev); err != nil {
			t.Fatalf("event %q: %v", block, err)
		}
		list = append(list, ev)
	}
	return list
}

// 流式：思考摘要、正文逐块发，签名挂在正文的第一块上；函数调用攒齐参数后一整块；最后一块带 finishReason 和用量。
func TestStreamer(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, &Request{Model: "claude-x"})
	for _, ev := range []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":999}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hmm."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" there"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tooluse_1","name":"f","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":10,"output_tokens":4}}`,
		`{"type":"message_stop"}`,
	} {
		s.Chunk([]byte(ev))
	}
	s.Finish()
	s.Finish() // 重复调用不再输出
	chunks := streamChunks(t, buf.String())
	var parts []string
	for _, c := range chunks {
		cand := c["candidates"].([]any)[0].(map[string]any)
		p := asJSON(t, cand["content"].(map[string]any)["parts"])
		if fr, ok := cand["finishReason"]; ok {
			p += " " + fr.(string) + " " + asJSON(t, c["usageMetadata"])
		}
		if c["modelVersion"] != "claude-x" || c["responseId"] != chunks[0]["responseId"] {
			t.Fatalf("chunk = %v", c)
		}
		parts = append(parts, p)
	}
	want := []string{
		`[{"text":"Hmm.","thought":true}]`,
		`[{"text":"Hi","thoughtSignature":"sig"}]`,
		`[{"text":" there"}]`,
		`[{"functionCall":{"args":{"a":1},"id":"tooluse_1","name":"f"}}]`,
		`[{"text":""}] STOP {"candidatesTokenCount":4,"promptTokenCount":10,"totalTokenCount":14}`,
	}
	if strings.Join(parts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("chunks:\n%s", strings.Join(parts, "\n"))
	}
}

// 只有签名的思考后面直接是函数调用：签名挂在函数调用上（同 Gemini 3）；中途出错发错误事件，之后不再输出。
func TestStreamerSignatureAndError(t *testing.T) {
	var buf bytes.Buffer
	s := NewStreamer(&buf, &Request{Model: "m"})
	for _, ev := range []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"f","input":{}}}`,
		`{"type":"content_block_stop","index":1}`,
	} {
		s.Chunk([]byte(ev))
	}
	s.Error(429, "rate limited")
	s.Finish()
	chunks := streamChunks(t, buf.String())
	if len(chunks) != 2 || !strings.Contains(asJSON(t, chunks[0]), `{"functionCall":{"args":{},"id":"t1","name":"f"},"thoughtSignature":"sig"}`) ||
		asJSON(t, chunks[1]) != `{"error":{"code":429,"message":"rate limited","status":"RESOURCE_EXHAUSTED"}}` {
		t.Fatalf("chunks = %s", asJSON(t, chunks))
	}
}
