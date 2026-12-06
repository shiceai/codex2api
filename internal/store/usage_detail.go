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
	// Request 是发给上游的请求的结构摘要（不含正文），只给上游返回了错误的请求记，排查请求为什么被拒。
	Request *UsageRequestSummary `json:"request,omitempty"`
	// RequestBody 是这次失败请求的完整请求体有没有存下（开了"保存失败请求的正文"时）：saved 已交给后台保存，
	// skipped 因限速或排队满没存；没开时为空。正文在 request_bodies 表里，按请求 ID 取。
	RequestBody string `json:"request_body,omitempty"`
	// WebSearch 是联网搜索：搜索词、搜了几次、几条结果，不是搜索时为空。
	WebSearch *UsageWebSearch `json:"web_search,omitempty"`
	// SystemTokens 是从输入里扣掉的 Kiro 系统提示（设置 → 价格的"扣除 Kiro 系统提示"），没扣时为 0。
	SystemTokens int64 `json:"system_tokens,omitempty"`
	// InputEstimate 是本地估算的输入 token，只在输入按上下文占用折算时记，和折算出的输入（含扣掉的系统提示）对照用：
	// Kiro 没返回的思考在占用里、被算进了输入。只记录，不参与计费。
	InputEstimate int64 `json:"input_estimate,omitempty"`
	// Cache 是提示缓存的模拟结果（设置 → 价格的"模拟提示缓存"），没模拟时为空。
	Cache *UsageCache `json:"cache,omitempty"`
	// StopReason 是回给客户端的结束原因（Messages 的 stop_reason），只在上游完整返回时记；UpstreamStopReason 是 Kiro
	// 给的原始值，没给时为空。看回复有没有被截断（max_tokens）、拒答（refusal）、上下文已满（model_context_window_exceeded）。
	StopReason         string `json:"stop_reason,omitempty"`
	UpstreamStopReason string `json:"upstream_stop_reason,omitempty"`
}

// UsageCache 是模拟的提示缓存：Kiro 不报 Claude 模型的缓存读写数，按官方规则算出（读写数在用量记录的
// cached_tokens、cache_write_tokens 里）。Write1h 是缓存写入里 1 小时档的部分。
type UsageCache struct {
	Simulated bool  `json:"simulated"`
	Write1h   int64 `json:"write_1h,omitempty"`
	// Aligned 表示按 credit 对齐过（设置 → 价格的"缓存读写按 credit 对齐"）：SimRead、SimWrite 是对齐前的缓存读取、
	// 写入；Capped 表示调到了极限仍没对齐（下游计费和 credit 折算还有差距）。
	Aligned  bool  `json:"aligned,omitempty"`
	SimRead  int64 `json:"sim_read,omitempty"`
	SimWrite int64 `json:"sim_write,omitempty"`
	Capped   bool  `json:"capped,omitempty"`
	// AlignRate、CreditPrice 是对齐时用的对齐倍率和 credit 单价（之后改了设置，这条记录仍按当时的值对齐）。
	AlignRate   float64 `json:"align_rate,omitempty"`
	CreditPrice float64 `json:"credit_price,omitempty"`
}

// UsageWebSearch 是一次联网搜索：Query 是搜索词（客户端最后一条用户消息，过长截断）。Requests 是成功的搜索次数，
// 按官方价另算搜索费（补算费用时也按它）；Results 是回给客户端的结果条数。失败的请求两者为 0。
type UsageWebSearch struct {
	Query    string `json:"query"`
	Requests int64  `json:"requests,omitempty"`
	Results  int    `json:"results,omitempty"`
}

// 失败请求正文的保存结果（UsageDetail.RequestBody）。
const (
	RequestBodySaved   = "saved"
	RequestBodySkipped = "skipped"
)

// UsageRequestSummary 是客户端 Messages 请求的结构摘要：只有计数和大小，不含文字内容。
type UsageRequestSummary struct {
	Bytes int `json:"bytes"` // 发给上游的请求体字节数
	// Turns 是 messages 的条数，Roles 是按角色（user、assistant）的条数。
	Turns int            `json:"turns"`
	Roles map[string]int `json:"roles,omitempty"`
	// TextChars 是 messages 里文字和思考的总字符数，SystemChars 是 system 的。
	TextChars   int `json:"text_chars"`
	SystemChars int `json:"system_chars"`
	// Media 是图片和文档，按媒体类型汇总；FunctionCalls、FunctionResponses 是 tool_use、tool_result 的个数。
	Media             []UsageMedia `json:"media,omitempty"`
	FunctionCalls     int          `json:"function_calls,omitempty"`
	FunctionResponses int          `json:"function_responses,omitempty"`
	// Tools 是自定义工具的个数，OtherTools 是服务端工具（如 web_search_20250305）的类型。
	Tools      int      `json:"tools,omitempty"`
	OtherTools []string `json:"other_tools,omitempty"`
	// Generation 是生成参数的关键字段（max_tokens、thinking、effort）。
	Generation map[string]any `json:"generation,omitempty"`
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

// 会话粘性认对话的依据（UsageAffinity.Source）：客户端给的会话标识，没有时按首条用户消息。
const (
	SessionClaudeCode      = "claude_code"       // 请求头 X-Claude-Code-Session-Id
	SessionClaudeCodeAgent = "claude_code_agent" // 同上，另有 X-Claude-Code-Agent-Id（子代理）
	SessionHeader          = "header"            // 请求头 X-Session-Id
	SessionPromptCacheKey  = "prompt_cache_key"  // OpenAI 请求体的 prompt_cache_key
	SessionFirstMessage    = "first_message"     // 首条用户消息
)

// UsageCost 是一条用量的费用和算法。单价是美元每百万 token，按百万分之一美元存整数。
type UsageCost struct {
	Nanos  int64  `json:"nanos"`  // 费用，十亿分之一美元，与 usage_records.cost_nanos 相同
	Model  string `json:"model"`  // 价格对应的型号（官方型号 ID，或手动价的模型名）
	Source string `json:"source"` // official / manual
	Input  int64  `json:"input"`
	// CacheRead 是命中缓存的输入的单价；官方没有单独的缓存价时与 Input 相同。
	CacheRead int64 `json:"cache_read"`
	// CacheWrite、CacheWrite1h 是写入缓存（5 分钟、1 小时）的输入的单价。
	CacheWrite   int64 `json:"cache_write,omitempty"`
	CacheWrite1h int64 `json:"cache_write_1h,omitempty"`
	Output       int64 `json:"output"`          // 输出和思考的单价
	Tier         bool  `json:"tier,omitempty"`  // 提示超过分档阈值，用了长提示的价格
	Promo        bool  `json:"promo,omitempty"` // 用了限时价
	// Backfilled 表示记录时还没有这个模型的价格，之后按当时有效的价格补算。
	Backfilled bool `json:"backfilled,omitempty"`
	// WebSearches 是联网搜索次数，WebSearch 是搜索的单价（美元每千次，按百万分之一美元存）：搜索费另加在 Nanos 里，
	// 是附加费用，不参与按 credit 对齐。
	WebSearches int64 `json:"web_searches,omitempty"`
	WebSearch   int64 `json:"web_search,omitempty"`
}

// UsageTimings 是最终那次尝试的耗时明细，单位毫秒。AcquireMs、TokenMs 是时长；其余是从收到请求起算的时间点
// （首字、总耗时在 UsageRecord 里）。nil 表示没有这项（如非流式没有首个上游事件）。
type UsageTimings struct {
	// CooldownWaitMs 是等冷却的累计时长：账号都在冷却、最早的很快恢复时先等再试（整个请求累计，不含在 AcquireMs 里）。
	CooldownWaitMs *int64 `json:"cooldown_wait_ms,omitempty"`
	AcquireMs      *int64 `json:"acquire_ms,omitempty"`     // 选号（含等并发名额）用时
	TokenMs        *int64 `json:"token_ms,omitempty"`       // 取 access token 用时（需要刷新时会慢）
	HeaderMs       *int64 `json:"header_ms,omitempty"`      // 上游返回响应头
	FirstEventMs   *int64 `json:"first_event_ms,omitempty"` // 流式第一个上游帧（含不带内容的帧）
	FirstTextMs    *int64 `json:"first_text_ms,omitempty"`  // 流式第一个正文：非思考的文本或工具调用
	// UpstreamMs 是上游在响应头 Server-Timing 里自报的处理时长（时长，不是时间点）：非流式约等于整个生成，
	// 流式接近首字。
	UpstreamMs *int64 `json:"upstream_ms,omitempty"`
	// MaxGapMs 是流式两次从上游读到数据之间的最长间隔（时长）：Kiro 把工具调用里很长的参数值生成完才一起发，写大文件时
	// 上游几分钟没有数据，用来定空闲超时（设置 → 账号调度 → 空闲超时）。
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
