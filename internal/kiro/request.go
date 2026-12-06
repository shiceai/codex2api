package kiro

import (
	"encoding/json"
	"math"
)

// Kiro 生成请求（generateAssistantResponse）的线上结构（未实抓核对）。
// API Key 凭据走 Kiro CLI 端点：origin 是 KIRO_CLI，不带 agentContinuationId，历史里的用户消息不带 modelId，
// 不带 profileArn。

// Request 是转换好的 Kiro 请求，由 BuildRequest 生成，可以多次发送（换号重试时复用）。
type Request struct {
	body wireRequest

	// Model 是发给上游的 Kiro 模型 ID。
	Model string
	// Thinking 表示客户端要了思考：上游的思考内容转成 thinking 块，否则当正文。
	Thinking bool
	// Effort 是发给上游的思考强度（low/medium/high/xhigh/max），没带时为空；记进用量。
	Effort string
	// InputEstimate 是本地估算的输入 token，上游没报用量时用它。
	InputEstimate int
	// ConversationID 是发给上游的会话 ID（同一个 Claude Code 会话不变）。
	ConversationID string
	// Dropped 是去掉的上游不支持的内容（服务端工具等），记日志用。
	Dropped []string
	// WebSearch 非空时这是单独的联网搜索请求（见 detectWebSearch），用 Client.WebSearch 发，不调用模型。
	WebSearch *WebSearch
	// toolNames 是缩短过的工具名 → 客户端原名，响应里还原。
	toolNames map[string]string
	// clientModel 是客户端请求里写的模型名，响应里原样回给客户端。
	clientModel string
	// contextWindow 是模型的上下文窗口（token），把上游的上下文占用百分比换算成输入 token；0 时按 200K。
	contextWindow int
	// systemOverhead 是 Kiro 自带的系统提示（token），按上下文占用百分比折算输入时扣掉；0 表示不扣。
	systemOverhead int
	// cacheShares 是模拟的提示缓存在输入里的占比，零值表示不模拟。
	cacheShares CacheShares
	// usageAdjust 是最终用量的调整（见 SetUsageAdjust），nil 表示不调整。
	usageAdjust func(*Usage)
	// omitThinking 表示回给客户端的思考块不带思考文字、只给签名（thinking.display，见 Thinking.omitsText）。
	omitThinking bool
	// thinkingSink 收下省掉的思考文字（见 SetThinkingSink），nil 表示不存。
	thinkingSink func(signature, text string)
}

// OmitsThinking 报告回给客户端的思考块是否不带思考文字（只给签名）。
func (r *Request) OmitsThinking() bool { return r.omitThinking }

// ShowThinking 让回给客户端的思考块总带上思考文字，不管客户端写的 display 和模型的默认（设置里"始终返回思考摘要"）。
func (r *Request) ShowThinking() { r.omitThinking = false }

// SetThinkingSink 设置省掉的思考文字的去处：思考块不带文字时，流正常结束后把每个带签名的思考块的签名和文字交给 f。
// 客户端回传"空文字 + 签名"时用 RestoreThinking 补回去：Kiro 回放思考要文字和签名都在。
func (r *Request) SetThinkingSink(f func(signature, text string)) { r.thinkingSink = f }

// SetUsageAdjust 设置最终用量的调整：上游没报 token 用量时，在扣掉系统提示、拆好缓存读写之后、回给客户端之前
// 调用一次，可以改输入和缓存读写的分配（如按 credit 对齐，见 relay），输入总量要不变。
func (r *Request) SetUsageAdjust(f func(*Usage)) { r.usageAdjust = f }

// CacheShares 是模拟的提示缓存（见 internal/promptcache）在输入里的占比，按本地估算算出：缓存读取、5 分钟写入、
// 1 小时写入各占整个输入的比例，其余是普通输入。On 为真表示模拟了（各占比可以都是 0：请求里没有断点）。
type CacheShares struct {
	On                   bool
	Read, Write, Write1h float64
}

// SetCacheShares 设置模拟的提示缓存占比。上游没报 token 用量时，按它把输入拆成普通输入、缓存读取和缓存写入；
// 上游报了的（含真实的缓存读写数）不用它。
func (r *Request) SetCacheShares(s CacheShares) { r.cacheShares = s }

// split 按占比把 total 个输入 token 拆成普通输入、缓存读取、缓存写入（含 1 小时档）和其中 1 小时档的部分，
// 相加等于 total。有输入时普通输入至少留 1 个：客户端常按"零不覆盖非零"合并 message_start 和 message_delta 的用量，
// 普通输入为 0 会让 message_start 里的估算值留下来。
func (s CacheShares) split(total int64) (input, read, write, write1h int64) {
	if total <= 0 {
		return total, 0, 0, 0
	}
	read = int64(math.Round(float64(total) * s.Read))
	write1h = int64(math.Round(float64(total) * s.Write1h))
	write = write1h + int64(math.Round(float64(total)*s.Write))
	if read+write > total {
		read = max(total-write, 0)
		write = total - read
		write1h = min(write1h, write)
	}
	input = total - read - write
	if input == 0 {
		input = 1
		switch {
		case write > write1h:
			write--
		case write > 0:
			write--
			write1h--
		default:
			read--
		}
	}
	return input, read, write, write1h
}

// simulated 报告是否模拟了提示缓存。
func (s CacheShares) simulated() bool { return s.On }

// SetContextWindow 设置模型的上下文窗口（来自模型目录的 maxInputTokens）。
func (r *Request) SetContextWindow(tokens int) { r.contextWindow = tokens }

// SetSystemOverhead 设置要从输入里扣掉的 Kiro 系统提示（token），0 表示不扣。只对按上下文占用百分比折算的输入生效，
// 上游直接报了 token 用量时不扣。
func (r *Request) SetSystemOverhead(tokens int) { r.systemOverhead = tokens }

// MarshalBody 返回发给上游的请求体。
func (r *Request) MarshalBody() ([]byte, error) { return json.Marshal(r.body) }

type wireRequest struct {
	ConversationState            conversationState `json:"conversationState"`
	AdditionalModelRequestFields *additionalFields `json:"additionalModelRequestFields,omitempty"`
}

type additionalFields struct {
	OutputConfig *effortField `json:"output_config,omitempty"`
	Reasoning    *effortField `json:"reasoning,omitempty"`
}

type effortField struct {
	Effort string `json:"effort"`
}

type conversationState struct {
	AgentTaskType   string         `json:"agentTaskType"`
	ChatTriggerType string         `json:"chatTriggerType"`
	CurrentMessage  currentMessage `json:"currentMessage"`
	ConversationID  string         `json:"conversationId"`
	History         []historyEntry `json:"history,omitempty"`
}

type currentMessage struct {
	UserInputMessage userInputMessage `json:"userInputMessage"`
}

// userInputMessage 是用户消息：当前消息带 modelId 和完整的 context；历史里的不带 modelId，
// context 只在有工具结果时才有。
type userInputMessage struct {
	Content string        `json:"content"`
	ModelID string        `json:"modelId,omitempty"`
	Origin  string        `json:"origin"`
	Images  []kiroImage   `json:"images,omitempty"`
	Context *inputContext `json:"userInputMessageContext,omitempty"`
}

type inputContext struct {
	EnvState    envState     `json:"envState"`
	Tools       []kiroTool   `json:"tools,omitempty"`
	ToolResults []toolResult `json:"toolResults,omitempty"`
}

type envState struct {
	OperatingSystem         string `json:"operatingSystem"`
	CurrentWorkingDirectory string `json:"currentWorkingDirectory"`
}

type kiroImage struct {
	Format string `json:"format"`
	Source struct {
		Bytes string `json:"bytes"`
	} `json:"source"`
}

type kiroTool struct {
	ToolSpecification struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			JSON any `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpecification"`
}

type toolResult struct {
	ToolUseID string           `json:"toolUseId"`
	Content   []map[string]any `json:"content"`
	Status    string           `json:"status,omitempty"`
	IsError   bool             `json:"isError,omitempty"`
}

// historyEntry 是一条历史：用户消息或助手消息，只有一个字段非空。
type historyEntry struct {
	User      *userInputMessage `json:"userInputMessage,omitempty"`
	Assistant *assistantMessage `json:"assistantResponseMessage,omitempty"`
}

type assistantMessage struct {
	Content          string            `json:"content"`
	ToolUses         []toolUse         `json:"toolUses,omitempty"`
	ReasoningContent *reasoningContent `json:"reasoningContent,omitempty"`
}

type toolUse struct {
	ToolUseID string `json:"toolUseId"`
	Name      string `json:"name"`
	Input     any    `json:"input"`
}

// reasoningContent 是历史里的思考：带签名的文字，或 redacted 的内容（二选一）。
type reasoningContent struct {
	ReasoningText *struct {
		Text      string `json:"text"`
		Signature string `json:"signature,omitempty"`
	} `json:"reasoningText,omitempty"`
	RedactedContent string `json:"redactedContent,omitempty"`
}

// SetClientModel 设置响应里回给客户端的模型名（模型别名解析前客户端写的名字），默认是请求体里的 model。
func (r *Request) SetClientModel(name string) {
	if name != "" {
		r.clientModel = name
	}
}

// CountTokens 本地估算 Messages 请求的输入 token（count_tokens 用）：先按发上游的规则转换，再数文字。
// 请求本身有问题时返回 *InvalidRequestError。
func CountTokens(req *MessagesRequest) (int, error) {
	r, err := BuildRequest(req)
	if err != nil {
		return 0, err
	}
	return r.InputEstimate, nil
}
