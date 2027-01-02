// Package upstream 是通用层看到的上游：上游适配实现的接口（凭据导入、登录授权、取令牌、刷新额度和模型目录、发请求、失败分类），
// 以及双方共用的数据形态（模型目录、额度窗口、用量、失败分类）。通用层只认这里的东西，不出现某个上游的特例。
//
// 中间格式是 OpenAI Responses：入站把客户端请求转成 Responses 请求体交给执行层，适配把上游的响应解包成 Responses 的
// 事件流（见 Stream）。
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
)

// Upstream 是一个上游适配。方法都可以并发调用。hc 是这个账号出口（直连或绑定的代理）上的客户端，见 outbound.Routes：
// 控制面请求（导入、刷新）用 Control，生成请求用 Data。
type Upstream interface {
	// Import 解析管理端粘贴的凭据并向上游核对：认出账号身份，取第一份快照（邮箱、套餐、模型目录、额度）。
	// 凭据不对或上游拒绝时返回 error（上游的拒绝是 *Failure）。settings 是要重新授权的账号的上游私有设置（新账号为空），
	// 适配据此选这次出网的客户端身份，和 hc 的 TLS 指纹出自同一个画像。
	Import(ctx context.Context, hc *http.Client, raw, settings string) (*Imported, error)
	// Token 返回调用上游用的访问令牌：凭据里的令牌还能用时直接给，快过期或 force（上游拒绝了这个令牌）时向上游刷新。
	// 刷新后凭据变了（令牌轮换）时 Token.Credential 是新凭据，通用层落库，之后的调用传新凭据。
	// 通用层保证同一个账号的 Token 不会并发调用。上游拒绝（凭据失效等）时返回 *Failure。
	Token(ctx context.Context, hc *http.Client, a Account, force bool) (Token, error)
	// Refresh 刷新账号的模型目录和（或）额度（what），只填要的部分；上游拒绝时返回 *Failure。
	Refresh(ctx context.Context, hc *http.Client, a Account, token string, what Parts) (Snapshot, error)
	// Send 发一个生成请求。拿到上游响应（含非 2xx）就返回；连不上时返回 error，请求没完整发出去时包成
	// outbound.NotSentError。2xx 时 Call.Stream 是 Responses 事件流（不管客户端要不要流式，适配都按流式取）。
	Send(ctx context.Context, hc *http.Client, a Account, token string, req *Request) (*Call, error)
	// Classify 给非 2xx 的上游响应分类。now 用于换算 Retry-After 等恢复时间。
	Classify(status int, h http.Header, body []byte, now time.Time) Failure
}

// Account 是适配看到的账号：身份和解密后的凭据（格式由适配自己定）。
type Account struct {
	ID         int64
	Identity   string
	Credential string
	// Settings 是账号的上游私有设置（JSON，格式由适配自己定，比如客户端画像选择），空串表示跟随适配的全局默认。
	// 通用层只透传、不解析（见 ClientProfiler）。
	Settings string
}

// Token 是 Upstream.Token 的结果。
type Token struct {
	// Access 是访问令牌，Expires 是它的过期时间（不知道时为零值，通用层按需缓存）。
	Access  string
	Expires time.Time
	// RenewAt 是通用层下次该来取令牌的时间，在此之前一直用缓存的；零值按快过期时来取。适配想提前续期时给。
	RenewAt time.Time
	// Credential 非空时是刷新后的新凭据（令牌轮换），通用层要落库。
	Credential string
	// RenewErr 非 nil 时提前续期失败了，Access 是原来的、到 Expires 之前还能用：通用层照常使用并告警。上游拒绝时是 *Failure。
	RenewErr error
}

// Imported 是一次导入的结果。
type Imported struct {
	// Identity 是账号在上游的身份，同一个账号重复导入时相同（防重复导入）。
	Identity string
	// Credential 是要存的凭据（通用层加密落库），Hint 是界面和日志里的称呼（打过码，不含凭据）。
	Credential string
	Hint       string
	Snapshot   Snapshot
}

// Parts 是 Refresh 要刷新的部分。
type Parts uint8

const (
	PartModels Parts = 1 << iota
	PartQuota
)

// Snapshot 是账号在上游的快照。Models、Quota 为 nil 表示这次没取（或上游没给），通用层保留旧的。
type Snapshot struct {
	Email string
	// Plan 是套餐的显示名，Tier 是套餐 ID（适配列出的套餐之一，见 PlanLister；免费套餐是 TierFree），决定没单独设置时
	// 的并发上限；不知道或没列出的套餐为空。
	Plan string
	Tier string
	// PlanExpires 是订阅的到期时间（付费套餐当前周期的结束），不知道时为零值。通用层据此在账号页标出快到期的账号、
	// 提前通知；套餐自动续费的，续费后适配给出新的到期时间。
	PlanExpires time.Time
	Models      []Model
	// ModelsTag 是 Models 的版本标记（上游给的，如目录响应的 ETag），上游不给时为空；生成响应里报的标记（Call.ModelsTag）
	// 和它不同时，通用层刷新这个账号的目录。
	ModelsTag string
	Quota     []QuotaWindow
	// ResetCredits 是可用的额度重置卡张数（见 ResetCrediter），随额度一起取；nil 表示这次没取额度或上游没有重置卡，
	// 通用层保留旧的。
	ResetCredits *int
	// Credits 是账号的付费点数（见 CreditReporter），随额度一起取；nil 表示这次没取额度或上游没报点数，通用层保留旧的。
	Credits *Credits
}

// TierFree 是免费套餐的 ID（见 Snapshot.Tier）：通用层据此认出降成免费的账号、不提醒免费账号的订阅到期。
const TierFree = "free"

// Plan 是适配列出的一个套餐：账号没单独设置并发上限时按套餐取默认值，管理端按套餐逐个设置。
type Plan struct {
	// ID 是套餐 ID（Snapshot.Tier 填它），Name 是显示名，Group 是管理端分组显示的组名。
	ID    string
	Name  string
	Group string
	// Codes 是归到这个套餐的上游套餐代码，管理端说明里列出。
	Codes []string
	// Concurrency 是默认并发上限。
	Concurrency int
	// Legacy 是这个套餐以前归到的档次（free、pro、ultra）：升级前按三档改过的并发上限带到这一档的各个套餐。新加的套餐
	// 为空。
	Legacy string
}

// PlanLister 是适配可以另外实现的接口：按套餐分别设置默认并发上限。不实现时所有账号用"其他套餐"的上限。
type PlanLister interface {
	// Plans 按管理端显示的顺序列出套餐。
	Plans() []Plan
}

// Plans 返回适配列出的套餐，没实现 PlanLister 时为 nil。
func Plans(up Upstream) []Plan {
	if l, ok := up.(PlanLister); ok {
		return l.Plans()
	}
	return nil
}

// Model 是模型目录里的一个模型。目录按适配推荐的顺序排，第一个是账号检测默认用的模型（便宜、快）。
type Model struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	MaxInputTokens  int    `json:"max_input_tokens,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	// Efforts 是模型支持的推理强度档位，按从低到高排；上游没给时为空。入站转换把客户端要的强度换成模型支持的档位时用。
	Efforts []string `json:"efforts,omitempty"`
	// Inputs 是模型能收的输入种类（如 text、image、audio）；上游没给时为空，当作不知道。入站转换决定能不能把音频交给
	// 模型时用（见 Accepts）。
	Inputs []string `json:"inputs,omitempty"`
	// Native 是这个模型在 Codex 模型目录格式（官方 Codex CLI 取的模型目录 {"models":[…]} 里的一项）里的原样对象：
	// 上游的目录就是这个格式时由适配给出，官方 Codex CLI 来取模型目录时原样转出（CLI 按它定模型的能力、提示词等）；
	// 给不出时为空。它不随目录存进 JSON：按内容另存一份（同样的对象只存一份，见 NativeID），号池加载时取回。
	Native json.RawMessage `json:"-"`
	// NativeID 是 Native 的内容标识（见 NativeKey），目录存库时由 MarshalModels 填上，号池按它取回 Native。
	NativeID string `json:"native,omitempty"`
}

// Accepts 报告模型能不能收 kind 这种输入（见 Inputs）；上游没给时为 false。
func (m Model) Accepts(kind string) bool {
	return slices.Contains(m.Inputs, kind)
}

// Op 是请求的种类。
type Op uint8

const (
	// OpResponses 是生成：Body 是 Responses 请求体，响应是 Responses 事件流（见 Upstream.Send）。零值。
	OpResponses Op = iota
	// OpImageGeneration、OpImageEdit 是生图、改图：Body 是 OpenAI Images 的 JSON 请求体，响应是 Images 的 JSON
	// （见 Imager）。
	OpImageGeneration
	OpImageEdit
)

// Image 报告是不是生图、改图。
func (o Op) Image() bool { return o == OpImageGeneration || o == OpImageEdit }

// Request 是一次生成请求。Body 是客户端的 Responses 请求体（入站已转好），Model 是要用的模型（别名解析后，
// 和 Body 里的可能不同，以它为准）。适配按上游的要求改写后发出。生图、改图（Op）的 Body 是 Images 的 JSON 请求体，
// 只用到 Model、Header、Conversation、WebSocket、Route。
type Request struct {
	Op    Op
	Model string
	Body  []byte
	// Native 是账号目录里这个模型的原样对象（见 Model.Native），适配据它决定请求里的选项（如官方客户端按目录声明带上的
	// 字段）；目录里没有原样对象时为空。
	Native json.RawMessage
	// Header 是客户端的请求头（已去掉下游的鉴权头和 Cookie），只读。通用层不挑，转不转、怎么转由适配按上游的协议定；
	// 没有客户端时（账号检测）为 nil。
	Header http.Header
	// Conversation 是通用层认出的对话（同一个 API Key 的同一个会话标识得到同一个值，不含原值），适配可以按它复用连接、
	// 续接上一轮。没有会话标识时按对话开头的内容认，开头相同的不同对话会是同一个值，续接前要核对历史；也认不出时为空。
	Conversation string
	// WebSocket 为 true 时允许适配用 WebSocket 这类长连接发（调度设置的开关），适配不支持时忽略。
	WebSocket bool
	// WebSocketWait 是没有现成连接时最多等新连接建好的时间（调度设置），等不到的这次改走 HTTP，连接建好后留给下一次；
	// 0 表示不等。
	WebSocketWait time.Duration
	// WebSocketIdle 是每个账号最多留的空闲连接数（调度设置），多出的由适配关掉闲置最久的；0 时按适配的默认。
	WebSocketIdle int
	// ClientWebSocket 为 true 时客户端经 WebSocket 连进来（见入站的 Responses WebSocket），响应头回不给客户端：
	// 要回给客户端的东西（如会话状态）由适配写成事件流里的事件，ClientHeader 通用层不转。
	ClientWebSocket bool
	// Timezone 是这次出口所在的时区（IANA 名，如 America/Los_Angeles）：客户端在请求内容里上报的本机时区由适配换成它
	// （各上游的客户端写法不同，适配自己认）；空时不改。
	Timezone string
	// StripWorkspaceGit 为 true 时，客户端在请求元数据里上报的工作区 Git 信息（仓库路径、远端地址、最新提交、有没有改动）
	// 由适配去掉，像客户端不在 Git 仓库里时一样（各上游的客户端写法不同，适配自己认）。生图、改图也用它。
	StripWorkspaceGit bool
	// RepairReasoning 为 true 时，历史里上游认不出的推理条目（对话从别处换过来、客户端没存下加密内容等）由适配去掉，
	// 被拒的重发一次，对话不会因此卡住（哪些认不出由适配定）。代价是模型看不到去掉的旧推理。
	RepairReasoning bool
	// Route 是这次出网的出口（含代理和 TLS 指纹）。适配用它走 WebSocket（Route.WS，指纹和 HTTP 不同）、或自己写
	// HTTP/1.1 请求（Route.PostOrdered，复刻官方的请求头顺序）。通用层没设时为 nil，适配回落到 hc 和 net/http。
	Route *outbound.Route
}

// Call 是一次 Send 的结果。
type Call struct {
	Status int
	// Proto 是和上游的连接方式：HTTP 响应的版本（如 HTTP/2.0），或 websocket；记进用量详情。
	Proto string
	// Reused 表示这次在已经建好的长连接上发出（如复用的 WebSocket）；Incremental 表示只发了新增的输入、接着这条连接
	// 上的上一个响应。都记进用量详情。
	Reused, Incremental bool
	Header              http.Header
	// Conn 是这次请求用的连接：是否复用、取得连接的用时、请求发完的时间，记进用量详情的耗时；适配没记时为零值。
	Conn outbound.ConnInfo
	// HeaderAt 是收到上游响应头的时间。
	HeaderAt time.Time
	// RequestID 是上游给的请求 ID（排查用），没有时为空。
	RequestID string
	// Body 非 2xx 时是上游的错误体（交给 Classify）；2xx 时同 Stream。
	Body io.ReadCloser
	// Stream 是 2xx 时的 Responses 事件流，非 2xx 时为 nil。
	Stream *Stream
	// ModelsTag 是上游在这次响应里报的模型目录版本标记（和 Snapshot.ModelsTag 同一种），和账号记的不同时通用层在后台
	// 刷新这个账号的目录；没报时为空。
	ModelsTag string
	// Sent 是实际发给上游的请求体（失败时做请求摘要、保存正文用）。
	Sent []byte
	// ClientHeader 是要回给客户端的响应头（如上游签发、客户端下次要带回来的会话状态），由适配从上游响应里挑出；
	// 中间格式（Responses）的入站成功时带上，没有时为 nil。
	ClientHeader http.Header
	// ServedModel 是上游报的这次实际用的模型，没报时为空。和请求的模型（Request.Model，不分大小写）不同时是上游把
	// 请求改派到了别的模型：通用层照常返回，记进用量、冷却账号的这个模型、发告警。
	ServedModel string
	// Credits 报告这次是套餐额度用完、靠点数放行的：执行层按适配的 CreditReporter 从响应头判断后填上（适配不用填），
	// 记进用量。
	Credits bool
}

// Pinger 是适配可以另外实现的接口：给出测代理延迟用的地址（上游的接入点，不带账号信息、不碰生成和额度接口）。
// 代理测试经代理请求它两次，第二次在已建好的连接上的往返就是延迟。不实现时代理测试只测出口。
type Pinger interface {
	PingURL() string
}

// InputLimiter 是适配可以另外实现的接口：官方客户端在本地拦下太长的用户输入、不发给上游。通用层在选号前照样拦下
// （返回和上游拒绝超长输入时一样的错误），上游不会收到官方客户端发不出的请求。不实现时不拦。
type InputLimiter interface {
	// MaxInputChars 是一条用户消息的文字最多多少字符（按 Unicode 字符数，图片、文件不算），0 表示不限。
	MaxInputChars() int
}

// VersionChecker 是适配可以另外实现的接口：请求里声明的官方客户端版本跟着官方的最新版走。通用层在后台定时调用
// CheckVersion（运维页的"官方版本检查"任务，也能手动运行），查过后把 ClientVersion 落库，下次启动时交给 UseVersion，
// 不用等查到才换回来。不实现时没有这个任务。
type VersionChecker interface {
	// CheckVersion 查一次官方客户端的最新版本，比现在声明的新就换用，返回结果说明（如"官方最新 1.2.3，请求声明 1.2.3"）。
	// 查不到时保留现在声明的版本、返回错误。适配自己决定查哪里、怎么出网。
	CheckVersion(ctx context.Context) (note string, err error)
	// ClientVersion 是现在声明的版本，通用层只存取、不解读。
	ClientVersion() string
	// UseVersion 换用落了库的版本（启动时）：适配自己判断，比现在声明的旧或认不出时不换。
	UseVersion(version string)
	// VersionLag 返回最近查到的官方最新版本，和它从什么时候起比声明的版本新（声明的跟上了或还没查到时 since 为零）。
	// 运维页据此提示声明的版本落后官方太久。
	VersionLag() (latest string, since time.Time)
}

// QuotaReporter 是适配可以另外实现的接口：上游在生成请求的响应头里带了额度时，从里面取出额度窗口，执行层顺带更新
// 账号的额度（号池马上换上，库里按账号限频写），不用等后台刷新。
type QuotaReporter interface {
	// QuotaFromHeader 从生成请求的响应头（任何状态码）取额度窗口。current 是账号现在的窗口：响应头只带了一部分时，
	// 其余的从它里面保留。响应头里没有额度时 ok 为 false。
	QuotaFromHeader(h http.Header, current []QuotaWindow, now time.Time) (windows []QuotaWindow, ok bool)
}

// Fingerprinter 是适配可以另外实现的接口：按账号给出出网该用的 TLS 指纹，让握手（JA3、JA4）复刻官方客户端。执行层
// 据此经对应指纹的连接出网（HTTP 控制面、数据面用 http，WebSocket 用 ws），同出口同指纹的连接才复用。通用层只认不透明
// 的 *outbound.Fingerprint，不解读画像；不实现时出网用 Go 默认 TLS。
type Fingerprinter interface {
	// Fingerprints 返回账号这次出网的指纹：http 用于 HTTP 请求（控制面和数据面），ws 用于 WebSocket 握手。任一为 nil
	// 表示该路径用 Go 默认 TLS。
	Fingerprints(acc Account) (http, ws *outbound.Fingerprint)
}

// ClientProfile 是一个可选的客户端画像（对上游呈现的客户端身份），供管理端展示与选择。通用层只认 ID 和显示名，
// 不解读画像的内容（指纹、UA 都在适配里）；UserAgent 是这个画像发生成请求时的 User-Agent（按当前客户端版本），
// 只供管理端显示。
type ClientProfile struct {
	ID        string
	Label     string
	UserAgent string
}

// ClientProfiler 是适配可以另外实现的接口：对上游呈现的客户端身份有多个可选画像（全局默认 + 按账号覆盖）。通用层据此
// 在管理端列画像、读写全局默认和按账号的选择，但不解读账号上游私有设置（Account.Settings）的格式——解析、合并都在适配里。
type ClientProfiler interface {
	// ClientProfiles 列出可选画像。DefaultProfile 是当前全局默认画像 ID；SetDefaultProfile 改全局默认（启动时从设置恢复，
	// 未知 ID 返回 error）。AccountProfile 从账号的上游私有设置读出画像 ID（空串表示跟随全局默认）；SetAccountProfile 把
	// 画像写进账号的上游私有设置（id 为空表示清除、跟随全局默认），返回新的设置串（未知 ID 返回 error）。
	ClientProfiles() []ClientProfile
	DefaultProfile() string
	SetDefaultProfile(id string) error
	AccountProfile(settings string) string
	SetAccountProfile(settings, id string) (string, error)
}

// KindLister 是适配可以另外实现的接口：列出 Classify 会给出的、本包 Kind 常量以外的失败分类（适配特有的）。
// 通用层把它们归到上游返回的失败（用量的失败来源、按来源筛选）。
type KindLister interface {
	Kinds() []Kind
}

// Authorizer 是适配可以另外实现的接口：在浏览器里登录上游账号来添加账号（OAuth 授权码加 PKCE）。通用层管授权会话
// （生成 state 和 PKCE 的 code_verifier，会话限时、只能完成一次）、核对回调里的 state；适配给出授权链接、用授权码换凭据。
// 回调地址是上游登记的本机地址，服务不监听：浏览器跳过去打不开，管理员把地址栏里的地址粘贴回来。
type Authorizer interface {
	// AuthURL 返回授权链接。session 是适配要留到换凭据时用的数据（通用层只保存不解读），不需要时为空。
	AuthURL(state, verifier string) (authURL, session string, err error)
	// Exchange 用回调里的授权码换凭据，返回的凭据交给 Import 按导入流程核对、添加。settings 同 Import。
	// 上游拒绝时返回 *Failure。
	Exchange(ctx context.Context, hc *http.Client, code, verifier, session, settings string) (string, error)
}

// ProxySpecifier 是适配可以另外实现的接口：导入的凭据里给账号指定了出网代理时（如别的网关导出的账号文件），取出
// 代理地址。通用层按它绑定新账号的代理（代理列表里没有的自动添加），导入的第一个请求就经它出网；没指定时用管理端选的。
type ProxySpecifier interface {
	// ImportProxy 返回凭据里指定的代理地址，空串表示指定了直连；没指定时 ok 为 false。指定了但写法不对时返回
	// ErrInvalidCredential。
	ImportProxy(raw string) (proxyURL string, ok bool, err error)
}

// Imager 是适配可以另外实现的接口：上游能生图、改图（OpenAI Images 的 generations、edits 接口）。不实现时号池里没有
// 能生图的账号。
type Imager interface {
	// CanImage 报告账号能不能生图（plan 是快照里的套餐名，见 Snapshot.Plan）：不能的账号不派生图请求。
	CanImage(plan string) bool
	// ImageModel 返回客户端没填模型时用的生图模型。
	ImageModel() string
	// SendImage 发一个生图或改图请求（req.Op）。拿到上游响应（含非 2xx）就返回，Call.Body 是响应体（2xx 时是 Images 的
	// JSON，用量见 ImageUsage），Stream 为 nil；连不上时同 Upstream.Send。非 2xx 交给 Upstream.Classify 分类。
	SendImage(ctx context.Context, hc *http.Client, a Account, token string, req *Request) (*Call, error)
}

// ResetCrediter 是适配可以另外实现的接口：上游给账号发额度重置卡，用掉一张就把账号的额度窗口重置（剩余回满）。
// 可用的张数随额度刷新放在 Snapshot.ResetCredits 里；通用层在管理端列出账号的卡、手动用卡，用完后刷新额度。
type ResetCrediter interface {
	// ResetCredits 列出账号的重置卡（含使用中、已用的）和可用的张数。上游拒绝时返回 *Failure。
	ResetCredits(ctx context.Context, hc *http.Client, a Account, token string) (credits []ResetCredit, available int, err error)
	// UseResetCredit 用一张卡，creditID 为空时由上游挑。key 是幂等键：结果不确定（超时、断线）时用同一个 key 重发，
	// 上游不会重复扣卡。上游拒绝时返回 *Failure。
	UseResetCredit(ctx context.Context, hc *http.Client, a Account, token, key, creditID string) (ResetOutcome, error)
}

// ResetCredit 是一张额度重置卡。
type ResetCredit struct {
	ID string
	// Status 是卡的状态（ResetCreditAvailable 等），认不出的原样给。
	Status             string
	Title, Description string
	GrantedAt          time.Time
	// ExpiresAt 是到期时间，零值表示不过期。
	ExpiresAt time.Time
}

// 重置卡的状态。
const (
	ResetCreditAvailable = "available" // 可用
	ResetCreditRedeeming = "redeeming" // 使用中
	ResetCreditRedeemed  = "redeemed"  // 已用
)

// ResetOutcome 是用卡的结果。
type ResetOutcome string

const (
	// ResetDone 表示额度已重置。
	ResetDone ResetOutcome = "reset"
	// ResetNothing 表示额度没用掉、不用重置，卡没扣。
	ResetNothing ResetOutcome = "nothing_to_reset"
	// ResetNoCredit 表示没有可用的卡（指定的卡已经不能用）。
	ResetNoCredit ResetOutcome = "no_credit"
	// ResetAlreadyUsed 表示这个幂等键或这张卡已经用过：同一个键重发时说明上次已经重置了。
	ResetAlreadyUsed ResetOutcome = "already_redeemed"
)

// ErrInvalidCredential 表示导入的凭据格式不对（没联网就发现了）。适配用 fmt.Errorf("%w：…", ErrInvalidCredential)
// 带上说明，管理端原样显示。
var ErrInvalidCredential = errors.New("凭据格式不对")
