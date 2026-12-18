package store

import (
	"context"
	"database/sql"
	"errors"
)

// UsageDetail 是用量记录的详情，序列化后存在 usage_records.detail_json，只在管理端的耗时悬浮和详情弹窗里用。
type UsageDetail struct {
	Timings *UsageTimings `json:"timings,omitempty"`
	// Slot 是选中账号时它的并发占用（含本次）和上限。
	Slot     *UsageSlot     `json:"slot,omitempty"`
	Attempts []UsageAttempt `json:"attempts,omitempty"`
	// Error 是最终失败的原因，成功时为空。
	Error *UsageError `json:"error,omitempty"`
	// ResponseID 是上游的请求 ID（响应头 x-amzn-requestid），向上游排查时用。
	ResponseID string `json:"response_id,omitempty"`
	// Cost 是费用的算法（按哪个价格、用了什么单价），没有算费用时为空。
	Cost *UsageCost `json:"cost,omitempty"`
	// Affinity 是会话粘性的结果，没开粘性或请求里没有用户消息时为空。
	Affinity *UsageAffinity `json:"affinity,omitempty"`
	// Request 是发给上游的请求的结构摘要（不含正文），给上游返回了错误的请求记，排查请求为什么被拒；上游删了推理的请求也记，
	// 排查推理为什么没用上。
	Request *UsageRequestSummary `json:"request,omitempty"`
	// RequestBody 是这次失败请求的完整请求体有没有存下（开了"保存失败请求的正文"时）：saved 已交给后台保存，
	// skipped 因限速或排队满没存；没开时为空。正文在 request_bodies 表里，按请求 ID 取。
	RequestBody string `json:"request_body,omitempty"`
	// StopReason 是响应的结束状态（Responses 的 status：completed、incomplete），只在上游完整返回时记；
	// UpstreamStopReason 是没完成的原因（incomplete_details.reason，如 max_output_tokens、content_filter），没有时为空。
	StopReason         string `json:"stop_reason,omitempty"`
	UpstreamStopReason string `json:"upstream_stop_reason,omitempty"`
	// Transport 是客户端和上游的连接方式，老记录为空。
	Transport *UsageTransport `json:"transport,omitempty"`
	// ReasoningRemoved 是上游从输入里删掉的推理条目数，按原因（如 model_mismatch），没删时为空。
	ReasoningRemoved map[string]int64 `json:"reasoning_removed,omitempty"`
	// Replayed 是 Chat、Anthropic 入站（和 Responses 入站的视频读取）把历史里几条回复换回了上游当时的原始输出（带着推理），
	// 没换时为 0。
	Replayed int `json:"replayed,omitempty"`
	// Image 是生图、改图请求的参数和结果，别的请求为空。
	Image *UsageImage `json:"image,omitempty"`
}

// UsageImage 是生图、改图请求的参数和结果，不含提示词和图片内容。Op 是 ImageOpGeneration 或 ImageOpEdit；PromptChars
// 是提示词的字符数；Size、Quality、Background、Format 是请求里写的（没写时为空），N 是请求的张数，Frames 是 GIF 的帧数
// （没写时都为 0）；Inputs 是改图输入的图片张数，Mask 表示带了遮罩。Returned 是上游返回的张数，Bytes 是返回的图片解码后的
// 总字节数；ServedSize、ServedQuality、ServedBackground、ServedFormat 是上游响应里写的（请求写 auto 时是实际用的），
// 没有时为空。失败的请求只有请求的部分。
type UsageImage struct {
	Op               string `json:"op"`
	PromptChars      int    `json:"prompt_chars"`
	Size             string `json:"size,omitempty"`
	Quality          string `json:"quality,omitempty"`
	Background       string `json:"background,omitempty"`
	Format           string `json:"format,omitempty"`
	N                int    `json:"n,omitempty"`
	Frames           int    `json:"frames,omitempty"`
	Inputs           int    `json:"inputs,omitempty"`
	Mask             bool   `json:"mask,omitempty"`
	Returned         int    `json:"returned,omitempty"`
	Bytes            int64  `json:"bytes,omitempty"`
	ServedSize       string `json:"served_size,omitempty"`
	ServedQuality    string `json:"served_quality,omitempty"`
	ServedBackground string `json:"served_background,omitempty"`
	ServedFormat     string `json:"served_format,omitempty"`
}

// 生图请求的种类（UsageImage.Op）。
const (
	ImageOpGeneration = "generation"
	ImageOpEdit       = "edit"
)

// UsageTransport 是一次请求的连接方式。Client 是客户端的（http 或 websocket，账号检测没有）；Upstream 是和上游的
// （upstream.Call.Proto：HTTP 的版本如 HTTP/2.0，或 websocket），没发到上游时为空。Reused、Incremental 同
// upstream.Call 的同名字段。
type UsageTransport struct {
	Client      string `json:"client,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	Reused      bool   `json:"reused,omitempty"`
	Incremental bool   `json:"incremental,omitempty"`
}

// 客户端的连接方式（UsageTransport.Client）。
const (
	TransportHTTP      = "http"
	TransportWebSocket = "websocket"
)

// 失败请求正文的保存结果（UsageDetail.RequestBody）。
const (
	RequestBodySaved   = "saved"
	RequestBodySkipped = "skipped"
)

// UsageRequestSummary 是 Responses 请求（中间格式）的结构摘要：只有计数和大小，不含文字内容。
type UsageRequestSummary struct {
	Bytes int `json:"bytes"` // 发给上游的请求体字节数
	// Turns 是 input 的条数（消息、工具调用和结果等），Items 是按条目类型（message、reasoning、function_call 等）的条数，
	// Roles 是消息按角色（user、assistant 等）的条数。
	Turns int            `json:"turns"`
	Items map[string]int `json:"items,omitempty"`
	Roles map[string]int `json:"roles,omitempty"`
	// TextChars 是 input 里文字、工具参数和结果、思考摘要的总字符数，SystemChars 是 instructions 的。
	TextChars   int `json:"text_chars"`
	SystemChars int `json:"system_chars"`
	// Media 是图片和文件，按媒体类型汇总；FunctionCalls、FunctionResponses 是工具调用和工具结果的个数。
	Media             []UsageMedia `json:"media,omitempty"`
	FunctionCalls     int          `json:"function_calls,omitempty"`
	FunctionResponses int          `json:"function_responses,omitempty"`
	// Tools 是自定义工具（function、custom）的个数，OtherTools 是内置工具（如 web_search）的类型。
	Tools      int      `json:"tools,omitempty"`
	OtherTools []string `json:"other_tools,omitempty"`
	// Generation 是生成参数的关键字段（max_output_tokens、effort、summary）。
	Generation map[string]any `json:"generation,omitempty"`
	// Sent 是增量续接时实际发给上游的部分（只有新增的输入，接着上一次响应）的摘要，不是增量续接时为空。
	Sent *UsageRequestSummary `json:"sent,omitempty"`
}

// UsageMedia 是一种媒体类型的 base64 内容（Bytes 为解码后的字节数）或按 URL、文件引用的内容（Files 个数）。
type UsageMedia struct {
	MimeType string `json:"mime_type"`
	Count    int    `json:"count"`
	Bytes    int    `json:"bytes,omitempty"`
	Files    int    `json:"files,omitempty"`
}

// UsageAffinity 是会话粘性的结果：Result 为 hit（沿用上次的账号）、switched（换了账号）、new（新对话）。
// 换号时 Reason 是上次的账号这次不能接的原因（见 pool.Affinity*），FromAccountID、FromAccount 是上次的账号。
// Source 是按什么认的对话（Session*），老记录为空（当时都按首条用户消息）。
type UsageAffinity struct {
	Result        string `json:"result"`
	Reason        string `json:"reason,omitempty"`
	FromAccountID int64  `json:"from_account_id,omitempty"`
	FromAccount   string `json:"from_account,omitempty"`
	Source        string `json:"source,omitempty"`
}

// 会话粘性认对话的依据（UsageAffinity.Source）：客户端给的会话标识，没有时按对话开头的内容。
const (
	SessionClaudeCode      = "claude_code"       // 请求头 X-Claude-Code-Session-Id
	SessionClaudeCodeAgent = "claude_code_agent" // 同上，另有 X-Claude-Code-Agent-Id（子代理）
	SessionHeader          = "header"            // 请求头 X-Session-Id
	SessionPromptCacheKey  = "prompt_cache_key"  // OpenAI 请求体的 prompt_cache_key
	SessionCodexTurn       = "codex_turn"        // 请求头 X-Codex-Turn-Metadata 里的 session_id（Codex CLI 生图时带）
	SessionCodexSubagent   = "codex_subagent"    // Codex CLI 子线程（子代理、审查等）带的主对话会话 ID，跟着主对话的账号
	SessionContent         = "content"           // 没有会话标识时按对话开头的内容（见 relay.Request.ContentKey）
)

// UsageCost 是一条用量的费用和算法。单价是美元每百万 token，按百万分之一美元存整数。
type UsageCost struct {
	Nanos  int64  `json:"nanos"`  // 费用，十亿分之一美元，与 usage_records.cost_nanos 相同
	Model  string `json:"model"`  // 价格对应的型号（官方型号 ID，或手动价的模型名）
	Source string `json:"source"` // official / manual
	Input  int64  `json:"input"`
	// CacheRead 是命中缓存的输入的单价；官方没有单独的缓存价时与 Input 相同。
	CacheRead int64 `json:"cache_read"`
	// CacheWrite、CacheWriteLong 是写入缓存（短留存、长留存，OpenAI 是 30 分钟、12 小时）的输入的单价。
	CacheWrite     int64 `json:"cache_write,omitempty"`
	CacheWriteLong int64 `json:"cache_write_long,omitempty"`
	Output         int64 `json:"output"` // 输出和思考的单价（生图、改图是图片输出的单价）
	// ImageInput、ImageCacheRead 是输入里图片的部分的单价（生图、改图，见 UsageRecord.ImageTokens），这时 Input、
	// CacheRead 是文字部分的单价；不是生图时为 0。
	ImageInput     int64 `json:"image_input,omitempty"`
	ImageCacheRead int64 `json:"image_cache_read,omitempty"`
	Long           bool  `json:"long,omitempty"` // 输入超过长上下文阈值，用了长上下文价
	// Band 是计价档位（flex、fast、ultrafast），标准档为空。
	Band string `json:"band,omitempty"`
	// WebSearch 是每次联网搜索的价格（百万分之一美元），没有联网搜索时为 0。
	WebSearch int64 `json:"web_search,omitempty"`
	// Backfilled 表示记录时还没有这个模型的价格，之后按当时有效的价格补算。
	Backfilled bool `json:"backfilled,omitempty"`
}

// UsageTimings 是最终那次尝试的耗时明细，单位毫秒。AcquireMs、TokenMs、ConnMs 是时长；其余是从收到请求起算的时间点
// （首字、总耗时在 UsageRecord 里）。nil 表示没有这项（如非流式没有首个上游事件）。
type UsageTimings struct {
	// KeyWaitMs 是等 API Key 并发名额的时长（Key 设了并发上限、排了队时才有）。
	KeyWaitMs *int64 `json:"key_wait_ms,omitempty"`
	// CooldownWaitMs 是等冷却的累计时长：账号都在冷却、最早的很快恢复时先等再试（整个请求累计，不含在 AcquireMs 里）。
	CooldownWaitMs *int64 `json:"cooldown_wait_ms,omitempty"`
	AcquireMs      *int64 `json:"acquire_ms,omitempty"` // 选号（含等并发名额）用时
	TokenMs        *int64 `json:"token_ms,omitempty"`   // 取 access token 用时（需要刷新时会慢）
	// ConnReused 表示复用了已有的上游连接，ConnMs 是取得连接的用时：新建时含连代理、TLS 握手，复用时接近 0。
	ConnReused *bool  `json:"conn_reused,omitempty"`
	ConnMs     *int64 `json:"conn_ms,omitempty"`
	// SentMs 是请求发完的时间，到 HeaderMs 之间是上游处理加一个往返。
	SentMs       *int64 `json:"sent_ms,omitempty"`
	HeaderMs     *int64 `json:"header_ms,omitempty"`      // 上游返回响应头
	FirstEventMs *int64 `json:"first_event_ms,omitempty"` // 流式第一个上游帧（含不带内容的帧）
	FirstTextMs  *int64 `json:"first_text_ms,omitempty"`  // 第一个输出（任何增量，含思考摘要）：含模型思考的等待
	// UpstreamMs 是上游在响应头 Server-Timing 里自报的处理时长（时长，不是时间点）：非流式约等于整个生成，
	// 流式接近首字。
	UpstreamMs *int64 `json:"upstream_ms,omitempty"`
	// MaxGapMs 是流式两次从上游读到数据之间的最长间隔（时长）：上游可能把很长的工具调用参数生成完才一起发，写大文件时
	// 几分钟没有数据，用来定空闲超时（设置 → 账号调度 → 空闲超时）。
	MaxGapMs *int64 `json:"max_gap_ms,omitempty"`
}

// UsageSlot 是账号的并发占用快照。
type UsageSlot struct {
	InUse int `json:"in_use"`
	Limit int `json:"limit"`
}

// UsageAttempt 是一次换号尝试。
type UsageAttempt struct {
	Try       int    `json:"try"`
	AccountID int64  `json:"account_id"`
	Account   string `json:"account"` // 尝试时的账号邮箱快照
	Model     string `json:"model"`   // 实际发给上游的模型
	// Status 是上游状态码；连接失败、取令牌失败时为 0。
	Status int `json:"status,omitempty"`
	// Result 是 success，或上游错误的分类（rate_limit、server_error 等），或 transport（连接、取令牌失败）。
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
	CooldownMs int64  `json:"cooldown_ms,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// UsageError 是请求最终失败的原因。
type UsageError struct {
	Kind    string `json:"kind"`              // 上游错误分类，或 transport
	Reason  string `json:"reason,omitempty"`  // 上游 ErrorInfo.reason
	Message string `json:"message,omitempty"` // 上游 error.message 或内部原因
	// Raw 是上游错误响应的原文（截到 4 KB），排查上游为什么拒绝时看。
	Raw string `json:"raw,omitempty"`
}

// UsageLogByID 按 ID 读一条带账号邮箱和 API Key 名称的用量记录。
func (s *Store) UsageLogByID(ctx context.Context, id int64) (*UsageLog, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT `+usageCols+`, COALESCE(a.email,''), COALESCE(k.name,''), COALESCE(k.prefix,'')
		FROM usage_records u
		LEFT JOIN accounts a ON a.id = u.account_id
		LEFT JOIN api_keys k ON k.id = u.api_key_id
		WHERE u.id = ?`, id)
	var l UsageLog
	err := scanUsage(row, &l.UsageRecord, &l.AccountEmail, &l.APIKeyName, &l.APIKeyPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}
