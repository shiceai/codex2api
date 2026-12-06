package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

// 非流式：文字、思考、工具调用分别进 content、reasoning_content、tool_calls；用量按 OpenAI 口径（prompt 含缓存读写）。
func TestConvertResponse(t *testing.T) {
	raw := `{"id":"msg_1","type":"message","role":"assistant","model":"x","content":[
		{"type":"thinking","thinking":"Let me think.","signature":"sig"},
		{"type":"text","text":"Calling."},
		{"type":"tool_use","id":"tooluse_1","name":"get_weather","input":{"city": "Paris"}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":20,"cache_creation_input_tokens":3}}`
	out, err := ConvertResponse([]byte(raw), "my-model")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          *string `json:"content"`
				ReasoningContent string  `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(out, &c); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.ID, "chatcmpl-") || c.Object != "chat.completion" || c.Model != "my-model" || len(c.Choices) != 1 {
		t.Fatalf("completion = %s", out)
	}
	ch := c.Choices[0]
	if ch.Message.Content == nil || *ch.Message.Content != "Calling." || ch.Message.ReasoningContent != "Let me think." ||
		ch.FinishReason != "tool_calls" || len(ch.Message.ToolCalls) != 1 {
		t.Fatalf("choice = %s", out)
	}
	if tc := ch.Message.ToolCalls[0]; tc.ID != "tooluse_1" || tc.Type != "function" || tc.Function.Name != "get_weather" ||
		tc.Function.Arguments != `{"city":"Paris"}` {
		t.Fatalf("tool call = %+v", tc)
	}
	if u := c.Usage; u.PromptTokens != 33 || u.CompletionTokens != 5 || u.TotalTokens != 38 || u.PromptTokensDetails.CachedTokens != 20 {
		t.Fatalf("usage = %+v", u)
	}
}

// 只有工具调用时 content 为 null。
func TestConvertResponseToolOnly(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"content":[{"type":"tool_use","id":"t","name":"f","input":{}}],"stop_reason":"tool_use"}`), "m")
	if err != nil || !strings.Contains(string(out), `"content":null`) || !strings.Contains(string(out), `"arguments":"{}"`) {
		t.Fatalf("out = %s, %v", out, err)
	}
}

func TestFinishReason(t *testing.T) {
	for stop, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "tool_use": "tool_calls",
		"max_tokens": "length", "model_context_window_exceeded": "length", "refusal": "content_filter", "": "stop"} {
		if got := finishReason(stop); got != want {
			t.Errorf("%q → %q, want %q", stop, got, want)
		}
	}
}
