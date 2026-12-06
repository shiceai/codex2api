package kiro

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Anthropic Messages 的请求结构，只取转换用得到的字段。这批先放在 kiro 包里；切换到 Kiro 时
// internal/anthropic 改成以 Messages 为中转格式，这些类型挪过去。

// MessagesRequest 是 /v1/messages 的请求体。
type MessagesRequest struct {
	Model        string        `json:"model"`
	MaxTokens    int           `json:"max_tokens,omitempty"`
	System       SystemPrompt  `json:"system,omitempty"`
	Messages     []Message     `json:"messages"`
	Tools        []Tool        `json:"tools,omitempty"`
	Thinking     *Thinking     `json:"thinking,omitempty"`
	OutputConfig *OutputConfig `json:"output_config,omitempty"`
	// ToolChoice、CacheControl 上游用不上，只给提示缓存的模拟用（见 internal/promptcache）：CacheControl 是顶层的自动断点。
	ToolChoice   json.RawMessage `json:"tool_choice,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
	Metadata     *struct {
		UserID string `json:"user_id,omitempty"`
	} `json:"metadata,omitempty"`
	Stream bool `json:"stream,omitempty"`
}

// ParseMessagesRequest 解析请求体。
func ParseMessagesRequest(body []byte) (*MessagesRequest, error) {
	var r MessagesRequest
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}
	return &r, nil
}

// SystemPrompt 是 system：字符串或 text 块数组，统一成块数组。
type SystemPrompt []Block

func (s *SystemPrompt) UnmarshalJSON(b []byte) error {
	blocks, err := decodeContent(b)
	*s = blocks
	return err
}

// Text 把 system 的文本块用换行连起来。
func (s SystemPrompt) Text() string {
	var parts []string
	for _, b := range s {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Message 是一条消息；content 为字符串时当成一个 text 块。
type Message struct {
	Role    string  `json:"role"`
	Content Content `json:"content"`
}

// Content 是消息内容块。
type Content []Block

func (c *Content) UnmarshalJSON(b []byte) error {
	blocks, err := decodeContent(b)
	*c = blocks
	return err
}

func decodeContent(b []byte) ([]Block, error) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil, nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, err
		}
		return []Block{{Type: "text", Text: s}}, nil
	}
	var blocks []Block
	err := json.Unmarshal(b, &blocks)
	return blocks, err
}

// Block 是一个内容块。不同类型用到不同字段。
type Block struct {
	Type string `json:"type"`
	// text
	Text string `json:"text,omitempty"`
	// image、document
	Source *Source `json:"source,omitempty"`
	Title  string  `json:"title,omitempty"`
	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result：content 是字符串或块数组
	ToolUseID     string          `json:"tool_use_id,omitempty"`
	ResultContent json.RawMessage `json:"content,omitempty"`
	IsError       bool            `json:"is_error,omitempty"`
	// thinking、redacted_thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
	// CacheControl 是这一块上的缓存断点，只给提示缓存的模拟用。
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// CacheControl 是缓存断点：type 为 ephemeral，ttl 为 5m（默认）或 1h。
type CacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// Source 是图片、文档的来源。
type Source struct {
	Type      string `json:"type"` // base64、url
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Tool 是客户端声明的工具。Type 非空且不是 custom 的是服务端工具（如 web_search_20250305）。
type Tool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// AllowedDomains、BlockedDomains 是联网搜索工具限定、排除的网站（见 WebSearch）。
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
	// CacheControl 是这个工具定义上的缓存断点，只给提示缓存的模拟用。
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// Thinking 是思考配置：type 为 enabled（带 budget_tokens）、adaptive 或 disabled；display 为 summarized 或 omitted，
// 决定回给客户端的思考块带不带思考文字，不写时按模型的官方默认（见 omitsThinkingByDefault）。
type Thinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

// omitsText 报告回给客户端的思考块是否不带思考文字（只给签名）：写了 display 就照它，没写时按模型的官方默认。
func (t *Thinking) omitsText(model string) bool {
	switch t.Display {
	case "omitted":
		return true
	case "summarized":
		return false
	}
	return omitsThinkingByDefault(model)
}

// enabled 报告客户端是否要了思考。
func (t *Thinking) enabled() bool {
	return t != nil && (t.Type == "enabled" || t.Type == "adaptive")
}

// OutputConfig 是 output_config，只用 effort。
type OutputConfig struct {
	Effort string `json:"effort,omitempty"`
}
