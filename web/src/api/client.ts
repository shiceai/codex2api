// 极简 API 客户端：带管理口令，统一错误处理。
const PW_KEY = 'codex2api_admin_pw'

export function getAdminPassword(): string {
  return localStorage.getItem(PW_KEY) ?? ''
}
export function setAdminPassword(pw: string) {
  localStorage.setItem(PW_KEY, pw)
}
export function clearAdminPassword() {
  localStorage.removeItem(PW_KEY)
}

export class ApiError extends Error {
  status: number
  // 部分接口在错误里带机器可读的原因，如同步时凭据已失效为 invalid_key。
  code?: string
  constructor(status: number, message: string, code?: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

// 口令失效（401）统一在这里处理：清掉保存的口令，交给 main.ts 注册的处理函数跳到登录页（带上当前地址，登录后回来）。
// 页面里不用各自判断 401：toastError 会跳过它，加载失败的说明用 errorMessage（401 时为空串），不会在跳走前闪一下报错；
// 循环里的批量操作遇到 401 要停下时用 isUnauthorized。
let unauthorizedHandler: (() => void) | null = null
export function onUnauthorized(fn: () => void) {
  unauthorizedHandler = fn
}

export function isUnauthorized(e: unknown): boolean {
  return e instanceof ApiError && e.status === 401
}

// errorMessage 是给页面显示的错误说明；口令失效时为空串（已经在跳登录页）。
export function errorMessage(e: unknown): string {
  return isUnauthorized(e) ? '' : (e as Error).message
}

// waitText 把 Retry-After（秒）换成"N 分钟"或"N 小时"，向上取整。
function waitText(retryAfter: string | null): string {
  const minutes = Math.max(1, Math.ceil(Number(retryAfter) / 60) || 1)
  return minutes < 60 ? `${minutes} 分钟` : `${Math.ceil(minutes / 60)} 小时`
}

// isDemo：演示站构建（vite build --mode demo）。正式构建里它是常量 false，演示相关的分支和模块都不会打包进去。
export const isDemo = import.meta.env.MODE === 'demo'

// password 不传时用保存的口令；传了（登录页校验口令）时口令不对只抛 401，不清口令、不跳转。
async function request<T>(method: string, path: string, body?: unknown, password?: string): Promise<T> {
  const pw = password ?? getAdminPassword()
  let status: number
  let data: unknown = undefined
  let retryAfter: string | null = null
  if (isDemo) {
    // 演示站没有服务器：请求交给浏览器里的模拟后端，返回的状态码和数据照常走下面的处理。
    const { demoRequest } = await import('@/demo/server')
    ;({ status, data } = await demoRequest(method, path, body, pw))
  } else {
    const headers: Record<string, string> = {}
    if (pw) headers['X-Admin-Password'] = pw
    if (body !== undefined) headers['Content-Type'] = 'application/json'
    const res = await fetch(path, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    })
    status = res.status
    retryAfter = res.headers.get('Retry-After')
    const text = await res.text()
    if (text) {
      try {
        data = JSON.parse(text)
      } catch {
        data = { error: text }
      }
    }
  }
  if (status < 200 || status >= 300) {
    if (status === 401 && password === undefined) {
      clearAdminPassword()
      unauthorizedHandler?.()
    }
    const d = data as { error?: string; code?: string } | undefined
    // 错误口令太多，这个地址的管理端被暂时锁定（429）：登录页和各页面的报错都显示中文说明和大约要等多久。
    if (status === 429 && d?.code === 'admin_locked') {
      throw new ApiError(429, `口令错误太多，已暂时锁定，约 ${waitText(retryAfter)}后再试`, d.code)
    }
    throw new ApiError(status, d?.error ?? `HTTP ${status}`, d?.code)
  }
  return data as T
}

// Session 是版本信息：version 是构建注入的版本号（正式版如 v0.1.0，开发构建如 v0.1.0-3-gabc1234-dirty，
// 本地 go run 为 dev）。
export interface Session {
  version: string
  // update 是查到的更新的版本（侧边栏提示），没有时不出现。
  update?: string
}

// --- 模型别名（设置页"模型"标签） ---
export interface ModelAliasSettings {
  use_presets: boolean
  // rules 是自定义规则：每行一条 别名 => 目标，别名可以用 * 通配，# 开头是注释。
  rules: string
}
export interface AliasRule {
  pattern: string
  target: string
}
export interface ModelAliasResponse {
  settings: ModelAliasSettings
  presets: AliasRule[]
}
// ModelListSettings 是对外模型列表的设置：hidden 是隐藏规则，每行一个完整模型名或带 * 的通配，# 开头是注释；
// list_aliases 为真时不带 * 的自定义别名也列出。
export interface ModelListSettings {
  hidden: string
  list_aliases: boolean
}
// PublicModel 是号池对外列出的一个模型：id 和 /v1/models 里的一致。
export interface PublicModel {
  id: string
  name: string
}
// ModelListResponse 带上号池对外列出的模型（不管隐藏规则）和能列出的自定义别名（按已保存的别名规则，不管开关），
// 管理端预览和点选用。
export interface ModelListResponse {
  settings: ModelListSettings
  models: PublicModel[]
  aliases: { id: string; target: string }[]
}
// AliasTestResult 是试解析的结果：target 是交给号池的名字，rule 是命中的规则（没走规则时为 null），
// resolved 是按家族和档位最终用的模型（号池里没有时不出现）。
export interface AliasTestResult {
  model: string
  target: string
  rule: AliasRule | null
  resolved?: string
}

// --- 版本与在线升级（版本弹窗） ---
export interface ReleaseInfo {
  version: string
  notes: string
  url?: string
  published_at?: number
}
// 升级进度：state 为空表示没有在升级。
export type UpgradeState = 'downloading' | 'verifying' | 'backing_up' | 'restarting' | 'failed'
export interface UpgradeProgress {
  state?: UpgradeState
  target?: string
  received?: number
  total?: number
  error?: string
}
export interface SystemView {
  // version 是运行中的版本；运行的是在线升级的程序时，base_version 是镜像、安装包自带的版本，installed_at 是在线升级的时间。
  version: string
  base_version?: string
  installed_at?: number
  deployment: 'docker' | 'systemd' | 'binary'
  can_check: boolean
  can_upgrade: boolean
  unsupported_reason?: string
  latest?: ReleaseInfo
  update_available: boolean
  checked_at?: number
  check_error?: string
  // failed 是停用的在线升级程序（连续起不来、文件和记录不符）。
  failed?: { version: string; reason: string }
  progress: UpgradeProgress
  // new_migrations 是在线升级后新版本执行过的迁移数；unknown_migrations 是当前程序不认识的迁移（库被更新的版本改过）。
  new_migrations?: number
  unknown_migrations?: string[]
}

// fetchSession 读版本信息；传 password 时用它校验口令（登录页），口令不对抛 401，不触发跳转。
export function fetchSession(password?: string): Promise<Session> {
  return request<Session>('GET', '/api/admin/session', undefined, password)
}

export const api = {
  get: <T>(p: string) => request<T>('GET', p),
  post: <T>(p: string, body?: unknown) => request<T>('POST', p, body),
  put: <T>(p: string, body?: unknown) => request<T>('PUT', p, body),
  del: <T>(p: string) => request<T>('DELETE', p),
}

// --- 类型 ---
// ModelInfo 是账号模型目录里的一个模型：上下文窗口（输入、输出 token 上限）上游没给时为 0；efforts 是支持的推理强度
// （从低到高），上游没给时没有。
export interface ModelInfo {
  id: string
  name: string
  max_input_tokens: number
  max_output_tokens: number
  efforts?: string[]
}
export type AccountState = 'ok' | 'cooling' | 'paused' | 'pending'
export interface Account {
  id: number
  // email 来自上游，取不到时为空（界面改用名称或 hint）。
  email: string
  name: string
  // hint 是凭据的标识（打过码，不含凭据），列表里没有邮箱和名称时用它称呼账号。
  hint: string
  // plan 是套餐的显示名，tier 是套餐 ID（决定没单独设置时的并发上限，见 PlanInfo），还没查过额度或认不出的套餐为空。
  plan: string
  tier: string
  // plan_expires_at 是订阅的到期时间（Unix 毫秒，付费套餐当前周期的结束），不知道时为 0。
  plan_expires_at: number
  status: string
  disabled_reason?: string
  // state 是账号此刻在号池里的状态：ok 正常（含预热中）、cooling 有模型在冷却、paused 暂停（代理问题）、pending 待处理
  // （停用），和概览的号池状态一致，账号页按它筛选。
  state: AccountState
  // 单独设置的并发上限，0 表示按套餐的默认值（列表接口的 concurrency_defaults）。
  max_concurrency: number
  // 取视图时该账号进行中的生成请求数（实时并发占用）；要实时刷新用 /api/admin/live（见 lib/live）。
  in_flight: number
  // 新号预热的情况，只在预热开启且还没预热完时有；要实时刷新用 /api/admin/live。
  warmup?: WarmupState
  cooldowns: Cooldown[]
  model_count: number
  models: ModelInfo[]
  // 模型目录上次刷新的 Unix 毫秒。
  models_refreshed_at: number
  // proxy 是绑定的代理，直连为 null；proxy_paused_until 是代理连不上后暂停调度的截止（Unix 毫秒），0 为没暂停。
  proxy: AccountProxy | null
  proxy_paused_until: number
  // quota 是额度窗口，还没查过额度的账号为 null（查过但上游没给时是空数组）；quota_refreshed_at 是上次查询的 Unix 毫秒。
  quota: QuotaWindow[] | null
  quota_refreshed_at: number
  // reset_credits 是可用的额度重置卡张数（随额度刷新），还没查到或上游没有重置卡时为 null。
  reset_credits: number | null
  // auto_reset_credits 是账号单独的自动使用重置卡设置：空串跟随全局，on 开，off 关。
  auto_reset_credits: AutoReset
  // credits 是付费点数（套餐额度用完后上游改扣点数），还没查到或上游没有点数时为 null；use_credits 是点数续用的开关；
  // on_credits 是此刻套餐额度用完了、在扣点数接着用（开了点数续用、点数能用）。
  credits: PaidCredits | null
  use_credits: boolean
  on_credits: boolean
  // quota_settings 是按额度窗口名的设置（limit 是调度上限，已用百分比）；quota_capped 是此刻用到了调度上限的窗口名，
  // 这些窗口管的模型到重置为止不派新请求。
  quota_settings: Record<string, QuotaSetting>
  quota_capped: string[]
  synced_at: number
  created_at: number
  // group_id 是所在的分组（0 为未分组），名称从分组列表取；tags 是标签，按添加先后排，只用来筛选和备注。
  group_id: number
  tags: string[]
  // profile 是账号单独覆盖的客户端画像 ID，空串表示跟随全局默认（见 ClientProfiles）。
  profile: string
}
// PaidCredits 是账号的付费点数：usable 是现在能接着用（有点数或不限量，没到消费上限），balance 是上游给的余额文本。
export interface PaidCredits {
  usable: boolean
  unlimited?: boolean
  balance?: string
}
// ResetCredit 是一张额度重置卡（GET /api/admin/accounts/{id}/reset-credits）：上游发的，用一张把账号的额度重置。
// status 是 available（可用）、redeeming（使用中）、redeemed（已用）；时间是 Unix 毫秒，expires_at 为 0 表示不过期。
export interface ResetCredit {
  id: string
  status: string
  title: string
  description: string
  granted_at: number
  expires_at: number
}
export interface ResetCreditList {
  credits: ResetCredit[]
  available: number
}
// QuotaForecast 是一个周期的容量预测（GET /api/admin/accounts/{id}/quota-forecast）：tokens、cost_nanos 是预计整个
// 周期的 Token 和费用，reason 不为空时没法预测；extrapolated 表示没有同长度的窗口，按 source 的窗口折算。
export interface QuotaForecast {
  period: 'week' | 'month'
  days: number
  extrapolated: boolean
  source: QuotaForecastSource | null
  tokens: number
  cost_nanos: number | null
  cost_incomplete: boolean
  preliminary: boolean
  reason: string
}
// QuotaForecastSource 是预测依据的额度窗口：已用比例（0～1）和本周期网关记下的用量（账号加入之后的）。
export interface QuotaForecastSource {
  name: string
  period_ms: number
  used: number
  reset_at: number
  observed_at: number
  tokens: number
  cost_nanos: number | null
}
// ResetOutcome 是用卡的结果（POST /api/admin/accounts/{id}/reset-credits/use）：reset 额度已重置；already_redeemed
// 这张卡或这个请求已经用过（重试时说明上次已重置）；nothing_to_reset 额度没用掉、卡没扣；no_credit 这张卡已不能用。
export type ResetOutcome = 'reset' | 'already_redeemed' | 'nothing_to_reset' | 'no_credit'
// ClientProfile 是一个客户端画像：对上游呈现的官方客户端身份（跑在哪个系统上，决定 TLS 握手和 UA）。
export interface ClientProfile {
  id: string
  label: string
  // user_agent 是这个画像发生成请求时的 User-Agent（按当前客户端版本），只供显示。
  user_agent: string
}
// ClientProfiles 是可选画像和全局默认（GET/PUT /api/admin/settings/client-profiles）；上游没有画像时 profiles 为空。
export interface ClientProfiles {
  profiles: ClientProfile[]
  default: string
}
// AccountGroup 是账号分组：Key 选了可用分组时只用这些分组的账号。accounts、keys 是分到这个组的账号数、选了它的 Key 数。
export interface AccountGroup {
  id: number
  name: string
  accounts: number
  keys: number
  created_at: number
  updated_at: number
}
// QuotaWindow 是一个额度窗口：一段时间内能用的量，用完后到重置时间恢复。name 是显示名（如"5 小时""每周"），
// models 是适用的模型（没有表示全部模型），remaining 是剩余比例（0～1），reset_at 是下次重置（Unix 毫秒），
// period_ms 是窗口长度；不知道的没有。
export interface QuotaWindow {
  name: string
  models?: string[]
  remaining: number
  reset_at?: number
  period_ms?: number
}
// QuotaSetting 是账号某个额度窗口的设置：limit 是调度上限（已用百分比 1～100），open_model 是重置后开窗用的模型；
// 没设的没有对应字段。
export interface QuotaSetting {
  limit?: number
  open_model?: string
}
// Cooldown 是账号某个模型生效中的冷却；until 为 Unix 毫秒，reason 是分类（rate_limit、quota_exhausted 等）。
export interface Cooldown {
  model: string
  until: number
  reason: string
}
// Concurrency 是账号没单独设置时的并发上限：plans 按账号的套餐（tier）取，没列到的套餐（含还没查到的）用 other。
export interface Concurrency {
  plans: Record<string, number>
  other: number
}
// PlanInfo 是上游适配列出的一个套餐：显示名、分组、归到它的上游套餐代码和默认并发上限。
export interface PlanInfo {
  id: string
  name: string
  group: string
  codes: string[]
  concurrency: number
  // accounts 是号池里这个套餐的启用账号数。
  accounts: number
}
export interface AccountList {
  accounts: Account[]
  concurrency_defaults: Concurrency
  // 避让阈值（百分比）：剩余额度（适用窗口里最紧的）低于它的账号选号时先避开。
  low_quota: number
  // 后台刷新额度的间隔（秒，0 为不刷新），用来提示额度可能已过期。
  quota_refresh: number
  // 自动使用重置卡的全局开关，账号跟随全局时按它。
  reset_credit_auto: boolean
}
export type AutoReset = '' | 'on' | 'off'
// ImportResult 是导入一份凭据的结果：created 为 false 表示这个账号已经导入过，换上了这次的凭据并重新同步；
// reenabled 表示账号之前因凭据无效被停用，这次核对成功、重新启用了。
export interface ImportResult {
  account: Account
  created: boolean
  reenabled: boolean
}
// OAuthStart 是登录添加账号的授权会话：授权链接和到期时间（Unix 毫秒），完成时带上 session_id。
export interface OAuthStart {
  session_id: string
  auth_url: string
  expires_at: number
}
// AccountStats 是账号详情的统计，按每次上游尝试算：各模型的尝试次数、成功次数、成功尝试的平均耗时，
// 以及最近的失败尝试（usage_id 是所在的用量记录，可打开调用详情）。
export interface ModelAttemptStat {
  model: string
  attempts: number
  success: number
  avg_ms: number
}
export interface AttemptError {
  usage_id: number
  created_at: number
  model: string
  status: number
  result: string
  error: string
  cooldown_ms: number
}
export interface AccountStats {
  models: ModelAttemptStat[]
  recent_errors: AttemptError[]
  // cost_nanos 是最终由这个账号完成的请求的费用合计（十亿分之一美元），一条都没算过时为 null。
  cost_nanos: number | null
}
// ProbeResult 是一次账号检测的结果：kind 是失败分类，cooldown_ms、disabled 是这次检测引起的冷却和停用原因。
export interface ProbeResult {
  ok: boolean
  model: string
  status?: number
  kind?: string
  message?: string
  reply?: string
  latency_ms: number
  cooldown_ms?: number
  disabled?: string
}
// RecheckResult 是检测一个被停用账号的结果：unbanned 已恢复并启用，banned 仍被停用，failed 没检测成（message 是原因）。
export interface RecheckResult {
  id: number
  email: string
  result: 'unbanned' | 'banned' | 'failed'
  model?: string
  status?: number
  kind?: string
  message?: string
}
// QuizQuestion 是一道降智检测题：match 是判定方式（contains 回答里有答案，exact 回答和答案一样），builtin 是内置题（不能改）。
export interface QuizQuestion {
  id: string
  name: string
  prompt: string
  answer: string
  match: 'contains' | 'exact'
  builtin?: boolean
}
// QuizOutcome 是一次答题的结果：答对、答错、没答成（上游出错、超时、没有回答）。
export type QuizOutcome = 'correct' | 'wrong' | 'failed'
// QuizResult 是一次答题的记录。question_name、expected 是答题时的题目名称和答案；reasoning_median 是同一次检测里
// 同一道题有效回答的推理 Token 中位数（不到 3 条时没有）；request_id 和用量记录对得上；失败时 status、error_kind、error 是原因。
export interface QuizResult {
  id: number
  account_id: number
  batch_id: number
  created_at: number
  question: string
  question_name: string
  expected: string
  model: string
  effort?: string
  outcome: QuizOutcome
  answer?: string
  input_tokens: number
  output_tokens: number
  reasoning_tokens: number
  reasoning_median?: number
  duration_ms: number
  served_model?: string
  request_id?: string
  status?: number
  error_kind?: string
  error?: string
}
// QuizJob 是降智检测任务的进度：total 是要答的题数，答了的按结果计数，没问的计进 skipped；running、queued 是正在答、
// 排队的账号；skipped_accounts 是开始时跳过的账号和原因。finished_at 有值时已结束。
export interface QuizJob {
  id: number
  started_at: number
  finished_at?: number
  stopping?: boolean
  model: string
  effort?: string
  total: number
  correct: number
  wrong: number
  failed: number
  skipped: number
  running: number[]
  queued: number[]
  skipped_accounts?: { id: number; reason: string }[]
}
// QuizState 是 GET /api/admin/quiz：当前或最近一次检测（没检测过时为 null）、全部检测题（内置在前）、各账号最近的答题
// （账号 ID → 新的在前，回答截短）。
export interface QuizState {
  job: QuizJob | null
  questions: QuizQuestion[]
  recent: Record<string, QuizResult[]>
}
// TokenPeriod 是 Token 上限的周期，按服务器时区划分。
export type TokenPeriod = 'day' | 'month' | 'total'
// ApiKeySettings 是 Key 可修改的名称和限制：expires_at 为 0 表示永不过期，token_limit 为 0 表示不限，
// allowed_models 为空表示不限制（支持 * 通配），group_ids 为空表示用全部账号；max_concurrency、rpm 是同时执行的请求数和
// 每分钟请求数上限，0 表示不限。
export interface ApiKeySettings {
  name: string
  expires_at: number
  token_limit: number
  token_period: TokenPeriod | ''
  allowed_models: string[]
  group_ids: number[]
  max_concurrency: number
  rpm: number
}
// ApiKey 是管理端的 Key：period_used 是本周期已用 Token（设了上限时），period_reset_at 是下次重置时间
// （每天、每月；总量为 0），recent 是近 30 天的请求数和 Token 数。
export interface ApiKey extends ApiKeySettings {
  id: number
  prefix: string
  status: string
  created_at: number
  last_used_at: number
  expired: boolean
  period_used: number
  period_reset_at: number
  recent: { requests: number; tokens: number; cost_nanos: number | null }
}
// KeyModelStat 是 Key 在某个请求模型上的用量（按最终请求）。
export interface KeyModelStat {
  model: string
  requests: number
  success: number
  tokens: number
  avg_ms: number
  cost_nanos: number | null
}
// 统计里的 cost_nanos 是算过费用的记录的费用合计（十亿分之一美元），一条都没算过时为 null。
export interface ModelStat {
  model: string
  requests: number
  prompt_tokens: number
  output_tokens: number
  total_tokens: number
  cost_nanos: number | null
  first_token_avg?: number // 成功请求的平均首字（毫秒），没有样本时没有
  rate_avg?: number // 平均速率（Token/秒，口径见 Overview.rate_avg），没有样本时没有
}
// UsageRecord 是一次请求的用量记录；null 表示没有这项数据（老记录，或非流式没有首字延迟）。
export interface UsageRecord {
  id: number
  request_id: string
  api_key_id: number
  account_id: number
  request_model: string
  resolved_model: string
  // upstream_model 是上游报的实际模型（一般不报，为空）；和 resolved_model 不同时是上游把请求换成了别的模型。
  upstream_model: string
  // protocol 是入站接口：anthropic（Anthropic Messages 接口）、openai（OpenAI Chat Completions 接口）、
  // openai_responses（OpenAI Responses 接口）或 openai_images（OpenAI Images 接口，生图、改图）。
  protocol: 'anthropic' | 'openai' | 'openai_responses' | 'openai_images'
  reasoning: string
  // service_tier 是请求的服务档位（Responses 的 service_tier，小写），没写时为空串。
  service_tier: string
  prompt_tokens: number
  output_tokens: number
  cached_tokens: number | null
  // cache_write_tokens 是写入缓存的输入（含在 prompt_tokens 里，和 cached_tokens 不重叠），null 表示没有这项数据。
  cache_write_tokens: number | null
  // cache_write_long_tokens 是 cache_write_tokens 里按 12 小时留存写入的部分，null 表示没有这项数据。
  cache_write_long_tokens: number | null
  thoughts_tokens: number | null
  total_tokens: number
  // web_search_calls 是回复里联网搜索的次数。
  web_search_calls: number
  // credits 是套餐额度用完后扣点数放行的请求，额度预测不算它。
  credits: boolean
  // image_tokens 是输入里图片的部分（含在 prompt_tokens 里），只有生图、改图有；它们的输出全是图片。
  image_tokens: number
  status_code: number
  stream: boolean
  first_token_ms: number | null
  latency_ms: number
  created_at: number
  client_ip: string
  user_agent: string
  // 老记录没有详情。
  detail?: UsageDetail
  // cost_nanos 是费用（十亿分之一美元）；null 表示没有算：没有 token，或还没有这个模型的价格。
  cost_nanos: number | null
}
// UsageTimings 是最终那次尝试的耗时明细（毫秒）：key_wait_ms（等 Key 的并发名额）、cooldown_wait_ms（整个请求累计等冷却）、
// acquire_ms、token_ms、conn_ms、upstream_ms、max_gap_ms 是时长，其余是从收到请求起算的时间点。
export interface UsageTimings {
  key_wait_ms?: number
  cooldown_wait_ms?: number
  acquire_ms?: number
  token_ms?: number
  conn_reused?: boolean // 复用了已有的上游连接
  conn_ms?: number // 取得连接的用时：新建时含连代理、TLS 握手
  sent_ms?: number // 请求发完
  header_ms?: number
  first_event_ms?: number
  first_text_ms?: number
  upstream_ms?: number
  max_gap_ms?: number // 流式两次收到上游数据的最长间隔（时长）
}
export interface UsageAttempt {
  try: number
  account_id: number
  account: string
  model: string
  status?: number
  result: string // success、上游错误分类，或 transport
  error?: string
  cooldown_ms?: number
  duration_ms: number
}
export interface UsageDetail {
  timings?: UsageTimings
  slot?: { in_use: number; limit: number }
  attempts?: UsageAttempt[]
  // raw 是上游错误响应的原文（截到 4 KB）。
  error?: { kind: string; reason?: string; message?: string; raw?: string }
  // response_id 是上游给的请求 ID。
  response_id?: string
  cost?: UsageCost
  affinity?: UsageAffinity
  // request 是上游返回了错误、或删了推理的请求的结构摘要（不含文字）；request_body 是开了"保存失败请求的正文"时有没有存下：
  // saved 已保存（可在详情里下载，可能已被清理），skipped 因限速没存。
  request?: UsageRequestSummary
  request_body?: 'saved' | 'skipped'
  // stop_reason 是上游响应的结束状态（completed、incomplete），只在上游返回了结果时有；upstream_stop_reason 是没完成的
  // 原因（如 max_output_tokens、content_filter），没有时没有。
  stop_reason?: string
  upstream_stop_reason?: string
  // transport 是连接方式，老记录没有。
  transport?: UsageTransport
  // reasoning_removed 是上游从输入里删掉的推理条目数，按原因（如 model_mismatch），没删时没有。
  reasoning_removed?: Record<string, number>
  // image 是生图、改图请求的参数和结果，别的请求没有。
  image?: UsageImage
}
// UsageImage 是生图、改图请求的参数和结果（不含提示词和图片）：size、quality、background、format 是请求里写的，n 是请求的
// 张数，frames 是 GIF 的帧数，inputs 是改图输入的图片张数，mask 表示带了遮罩；returned 是上游返回的张数，bytes 是返回的
// 图片解码后的总字节数，served_* 是上游响应里写的（请求写 auto 时是实际用的）。失败的请求只有请求的部分。
export interface UsageImage {
  op: 'generation' | 'edit'
  prompt_chars: number
  size?: string
  quality?: string
  background?: string
  format?: string
  n?: number
  frames?: number
  inputs?: number
  mask?: boolean
  returned?: number
  bytes?: number
  served_size?: string
  served_quality?: string
  served_background?: string
  served_format?: string
}
// UsageTransport 是一次请求的连接方式：client 是客户端的（http、websocket），upstream 是和上游的（HTTP 的版本如
// HTTP/2.0，或 websocket，没发到上游时没有）；reused 表示在已建好的长连接上发出，incremental 表示只发了新增的输入。
export interface UsageTransport {
  client?: string
  upstream?: string
  reused?: boolean
  incremental?: boolean
}
// UsageRequestSummary 是客户端请求的结构摘要：bytes 发给上游的请求体字节数，turns 条数、items 按条目类型（message、
// reasoning、function_call 等）、roles 消息按角色，text_chars、system_chars 文字字符数，media 按媒体类型的 base64 内容
// （count、bytes）和按 URL、文件引用的内容（files），tools 自定义工具个数、other_tools 服务端工具，generation 生成参数的
// 关键字段；sent 是增量续接时实际发给上游的部分（只有新增的输入）。
export interface UsageRequestSummary {
  bytes: number
  turns: number
  items?: Record<string, number>
  roles?: Record<string, number>
  text_chars: number
  system_chars: number
  media?: { mime_type: string; count: number; bytes?: number; files?: number }[]
  function_calls?: number
  function_responses?: number
  tools?: number
  other_tools?: string[]
  generation?: Record<string, unknown>
  sent?: UsageRequestSummary
}
// UsageAffinity 是会话粘性的结果：hit 沿用绑定的账号，diverted 原账号暂时接不了、临时借了别的账号（绑定不变），
// switched 原账号恢复不了、换号并改绑（reason 是原账号这次不能接的原因，from_account 是原账号），new 新对话。
// source 是按什么认的对话（Claude Code 会话头、X-Session-Id、prompt_cache_key，Codex 子代理按主对话的会话，都没有时 content 按对话开头的内容）。
export interface UsageAffinity {
  result: 'hit' | 'diverted' | 'switched' | 'new'
  reason?: string
  from_account_id?: number
  from_account?: string
  source?: 'claude_code' | 'claude_code_agent' | 'header' | 'prompt_cache_key' | 'codex_turn' | 'codex_subagent' | 'content'
}
// UsageCost 是一条用量的费用和算法：nanos 是费用（十亿分之一美元）；input、cache_read、output 是用的单价
// （百万分之一美元每百万 token），model、source 是价格对应的型号和来源；band 是计价档位（标准档没有），long 表示
// 用了长上下文价；web_search 是每次联网搜索的价格（百万分之一美元，没有搜索时没有）；backfilled 表示记录时还没有
// 价格，之后补算的。
export interface UsageCost {
  nanos: number
  model: string
  source: PriceSource
  input: number
  cache_read: number
  // cache_write、cache_write_long 是写入缓存（30 分钟、12 小时）的单价。
  cache_write?: number
  cache_write_long?: number
  // output 是输出和推理的单价，生图、改图是图片输出的单价。
  output: number
  // image_input、image_cache_read 是生图、改图输入里图片的部分的单价，这时 input、cache_read 是文字部分的单价。
  image_input?: number
  image_cache_read?: number
  band?: Exclude<PriceBandName, 'standard'>
  long?: boolean
  web_search?: number
  backfilled?: boolean
}
// UsageLog 是带账号邮箱和 API Key 名称的用量记录；账号或 Key 已删除时为空串。
// UsageModel 是用量里出现过的一个请求模型（客户端填的名字）和它的请求数，用量页搜索的候选。
export interface UsageModel {
  model: string
  requests: number
}
export interface UsageLog extends UsageRecord {
  account_email: string
  api_key_name: string
  api_key_prefix: string
  // source 是失败来源：上游返回错误、网关拦截或中止、连不上上游、客户端断开；成功和没有分类的老记录没有。
  source?: FailureSource
}
export type FailureSource = 'upstream' | 'gateway' | 'network' | 'client'
// HourlyUsage 是一个小时的用量；start 是这一小时的起点（Unix 毫秒），errors 是非 2xx 请求数。
// cached_tokens 含在 prompt_tokens 里，thoughts_tokens 不含在 output_tokens 里；first_token_*、latency_p50 是
// 这一小时成功请求的耗时分位数（毫秒），没有样本时没有。
export interface HourlyUsage {
  start: number
  requests: number
  errors: number
  prompt_tokens: number
  output_tokens: number
  cached_tokens: number
  thoughts_tokens: number
  total_tokens: number
  cost_nanos: number // 算过费用的请求的费用合计
  first_token_p50?: number
  first_token_p95?: number
  latency_p50?: number
}
// UsageSummary 是一段时间的用量合计：successes 是 2xx 的请求数，cached_tokens 含在 prompt_tokens 里，
// unpriced 是有 Token 却没算出费用的请求数（费用因此偏低）。
export interface UsageSummary {
  requests: number
  successes: number
  prompt_tokens: number
  output_tokens: number
  cached_tokens: number
  total_tokens: number
  cost_nanos: number
  unpriced: number
}
// HealthBucket 是请求健康的一格（15 分钟）：可用率 = success /（success + upstream + local），caller 是调用方
// 自己造成的失败（请求本身有错、客户端断开、被 Key 或过滤规则拦下等），不算进可用率。
export interface HealthBucket {
  start: number
  success: number
  upstream: number
  local: number
  caller: number
  first_token_avg?: number // 这一格成功请求的平均首字（毫秒），没有样本时没有
  rate_avg?: number // 这一格的平均速率（Token/秒，口径见 Overview.rate_avg），没有样本时没有
}
// AccountUsage 是一个账号今日的用量；name 是名称（没有时是邮箱或凭据标识），账号已删除时 name、email 为空；plan 是
// 套餐的显示名（还没查过额度为空），tier 是套餐 ID。
export interface AccountUsage {
  account_id: number
  name: string
  email: string
  plan: string
  tier?: string
  requests: number
  errors: number
  total_tokens: number
  last_at: number
  in_flight: number
  first_token_avg?: number // 今日成功请求的平均首字（毫秒），没有样本时没有
  rate_avg?: number // 今日的平均速率（Token/秒，口径见 Overview.rate_avg），没有样本时没有
}
// PoolStatus 是号池里各状态的账号数（互斥）：cooling 有模型在冷却（其它模型照常可用），paused 是代理连不上、
// 代理停用或只用绑定代理的账号时没绑代理；banned、token_invalid 是停用里因条款封禁、令牌失效被自动停用的。
// slots 是能接请求的账号（可用、冷却、预热）的并发上限之和。
export interface PoolStatus {
  total: number
  available: number
  cooling: number
  warming: number
  paused: number
  disabled: number
  banned: number
  token_invalid: number
  unsynced: number
  slots: number
  in_flight: number
  // limit_min、limit_max 是能接请求的账号里单个账号并发上限的最小、最大值，没有时为 0。
  limit_min: number
  limit_max: number
}
// UsageTotals 是全部用量的累计（含已按保留期清理掉的），since 是统计起点。
export type UsageTotals = UsageSummary & { since: number }
// UsageStats 是用量页的统计：summary 是当前时间范围和筛选条件下的合计（同记录列表），totals 是全部用量的累计。
export interface UsageStats {
  summary: UsageSummary
  totals: UsageTotals
}
// Overview 是概览：today 从请求里的 since（管理端传本地今天零点）起到现在，yesterday 是昨天同一时段（算较昨日），
// totals 是全部用量（含已按保留期清理掉的，since 是统计起点）；hourly 是从起点起的 24 个小时，health 是 96 格。
export interface Overview {
  today: UsageSummary
  yesterday: UsageSummary
  totals: UsageTotals
  first_token_avg?: number // 今日成功请求的平均首字（毫秒），没有样本时没有
  // 今日的平均速率（Token/秒）：成功请求的（输出 + 推理）合计 ÷ 生成用时（总耗时 − 首字）合计，输出加推理不足 20 个
  // Token 的和生图不算；没有样本时没有。
  rate_avg?: number
  hourly: HourlyUsage[]
  health: HealthBucket[]
  usage_by_model: ModelStat[]
  by_account: AccountUsage[]
  pool: PoolStatus
}
// Live 是 /api/admin/live 的实时并发：in_flight 是账号 ID（字符串键）→ 进行中请求数，total 是总数，
// warmup 是还在新号预热的账号（账号 ID → 预热情况，预热关闭时为空），pool_pause 是生效中的封禁后全池暂停（没有时为 null），
// now 是服务器时间（Unix 毫秒）。
export interface Live {
  in_flight: Record<string, number>
  total: number
  warmup?: Record<string, WarmupState>
  pool_pause?: PoolPause | null
  now: number
}
// PoolPause 是封禁后的全池暂停：有账号因条款封禁被停用后整个号池暂停到 until，期间请求返回 503。
// account 是触发暂停的账号（名称，没有名称时是邮箱）。
export interface PoolPause {
  since: number
  until: number
  account_id: number
  account: string
}
// WarmupState 是还在新号预热的账号此刻的情况。进度按号龄和成功数各算一份取较大者，任一达标即预热完成。
export interface WarmupState {
  progress: number // 0～1
  successes: number // 已攒的成功数（重启清零）
  success_target: number // 0 表示不按成功数
  age_minutes: number
  age_target: number // 分钟，0 表示不按号龄
  limit: number // 预热后的并发上限
  normal: number // 正常并发上限
  interval_ms: number // 同一账号两次请求的最小间隔
}
// Scheduling 是调度与容错设置，时长都以秒为单位；quota_refresh 为 0 表示关闭后台刷新，low_quota 是百分比，stream_idle（流式空闲超时）为 0 表示不断开。
export interface Scheduling {
  // concurrency_plans 是改过默认并发上限的套餐（套餐 ID 到上限，没列的用套餐的默认值），保存时整个替换；concurrency 是
  // 没列到的套餐（含还没查到套餐的）的上限。
  concurrency_plans: Record<string, number>
  concurrency: number
  slot_wait: number
  max_attempts: number
  // connect_retries 是请求没发到上游（连不上代理或上游）时同一账号最多重试几次（0～3），不算在 max_attempts 里。
  connect_retries: number
  cooldown_wait: number
  rate_limit_base: number
  rate_limit_max: number
  server_error_cooldown: number
  quota_refresh: number
  low_quota: number
  stream_idle: number
  require_proxy: boolean
  // strategy 是选号方式：round_robin 轮询、smart 智能、reset_first 重置优先。reset_window、reset_tolerance_minutes 是
  // 重置优先比较的窗口（long 长周期、short 短周期）和容差（0～1440 分钟，0 表示只用最早重置的）。
  strategy: Strategy
  reset_window: ResetWindow
  reset_tolerance_minutes: number
  // sticky_mode 是会话粘性的方式：off 关闭、preferred 优先、strict 严格；sticky 是旧的开关（不是关闭时为 true），
  // 服务端照它写，撤销升级后的旧版本照样能读。sticky_ttl 是对话闲置多久后不再粘（秒）。
  sticky: boolean
  sticky_mode: StickyMode
  sticky_ttl: number
  // tos_pause 是封禁保护：账号被上游停用后整个号池暂停 tos_pause_hours 小时（1～72）。
  tos_pause: boolean
  tos_pause_hours: number
  // upstream_websocket 为 true 时上游支持的话生成请求走 WebSocket（同一对话复用连接）；upstream_websocket_wait_ms 是
  // 新对话最多等连接建好的毫秒数（0～15000），等不到的这次走 HTTP；upstream_websocket_idle 是每个账号最多留的空闲连接数
  // （1～64），多出的关掉闲置最久的。
  upstream_websocket: boolean
  upstream_websocket_wait_ms: number
  upstream_websocket_idle: number
  // key_queue、key_queue_wait 是 API Key 并发满了时每个 Key 最多排队的请求数（0～100）和最多等的秒数（0～120），
  // 任一为 0 时不排队、立即拒绝。
  key_queue: number
  key_queue_wait: number
  // window_open_* 是定时开窗：开关、cron 表达式（五段，可以几条）、用的模型、按哪个时区算（保存时填浏览器的时区）。
  window_open_enabled: boolean
  window_open_cron: string[]
  window_open_model: string
  window_open_timezone: string
  // timezone_rewrite 为 true 时，客户端在请求里上报的时区换成账号出口的时区（代理手动指定的，没有时用测出的），直连或
  // 代理没有时用 timezone_default（IANA 名，空表示不设，此时不改）。
  timezone_rewrite: boolean
  timezone_default: string
  // strip_workspace_git 为 true 时去掉客户端在请求元数据里上报的工作区 Git 信息（仓库路径、远端地址、最新提交、有没有改动）。
  strip_workspace_git: boolean
  // reset_credit_* 是自动使用额度重置卡：开关（账号可单独开关）、长周期额度剩余不超过多少（百分比）时用、
  // 到期前多少分钟用（0 表示不按到期用）。
  reset_credit_auto: boolean
  reset_credit_max_remaining: number
  reset_credit_lead_minutes: number
  // reroute_cooldown_hours 是上游把请求换成别的模型后，账号这个模型冷却的小时数（0～168，0 表示不冷却、只记录告警）。
  reroute_cooldown_hours: number
  // repair_reasoning 为 true 时去掉历史里上游认不出的推理条目（没有加密内容的、加密内容验证不过的），对话不会因此卡住。
  repair_reasoning: boolean
}
export type StickyMode = 'off' | 'preferred' | 'strict'
export type Strategy = 'round_robin' | 'smart' | 'reset_first'
export type ResetWindow = 'long' | 'short'
export interface SchedulingResponse {
  settings: Scheduling
  defaults: Scheduling
  // plans 是上游适配列出的套餐（按套餐设置默认并发上限），没列时为空。
  plans: PlanInfo[]
}
// Warmup 是新号预热与请求节奏设置：间隔用毫秒、号龄用分钟。
export interface Warmup {
  enabled: boolean
  initial_concurrency: number
  successes: number
  age_minutes: number
  initial_interval_ms: number
  min_interval_ms: number
}
export interface WarmupResponse {
  settings: Warmup
}
// Metering 是用量口径：downstream_rate 是下游计费倍率（0 表示不设）。
export interface Metering {
  downstream_rate: number
}
export interface MeteringView {
  settings: Metering
}
// --- 价格 ---

export type PriceSource = 'official' | 'manual'
// PriceRates 是一组单价，百万分之一美元每百万 token；cache_read（缓存读取）、cache_write（30 分钟写入）、
// cache_write_long（12 小时写入）缺省时按输入价算。
export interface PriceRates {
  input: number
  output: number
  cache_read?: number
  cache_write?: number
  cache_write_long?: number
}
// PriceBand 是一个服务档位的价格：短上下文的单价，long 是输入超过 threshold 个 token 时的价格。
export interface PriceBand extends PriceRates {
  long?: PriceRates & { threshold: number }
}
// PriceBandName 是计价档位：标准、Flex、Fast（请求写 priority 或 fast）、Ultrafast。
export type PriceBandName = 'standard' | 'flex' | 'fast' | 'ultrafast'
// Price 是一个模型的价格：各档位的价格（没有的档位缺省），web_search 是每次联网搜索的价格（百万分之一美元）；
// ref 是手动价按哪个模型计价（这时没有档位，用那个模型的价格）；image 是图片模型（如 gpt-image-2）输入里图片的部分
// 和输出的单价（只有官方价有），这时各档位是文字输入的单价。
export type Price = Partial<Record<PriceBandName, PriceBand>> & { web_search?: number; ref?: string; image?: PriceRates }
export interface PriceEntry {
  model: string
  source: PriceSource
  vendor?: string
  name?: string
  price: Price
  updated_at: number
}
// PriceRow 是价格页的一行：号池里的一个模型（ids 是号池里的模型 ID），或只剩手动价的模型。manual 是手动价（只含
// 设了的档位），official 是官方价；每个档位手动价优先。手动价按别的模型计价时 ref 是那个模型现在生效的价格（那个
// 模型没有价格时为 null）。
export interface PriceRow {
  model: string
  ids: string[]
  manual: PriceEntry | null
  official: PriceEntry | null
  ref: PriceTarget | null
}
// PriceTarget 是一个模型和它现在生效的价格（各档位手动价优先于官方价）。
export interface PriceTarget {
  model: string
  price: Price
}
export interface PriceSourceStatus {
  vendor: string
  url: string
  ok: boolean
  error?: string
  prices: number
  skipped?: { model: string; reason: string }[]
  success_at: number
}
export interface PricesView {
  status: { attempt_at: number; sources?: PriceSourceStatus[] | null }
  auto_sync: boolean
  models: PriceRow[]
  // targets 是可以被参照的模型（有价格、自己不按别的模型计价），按名字排序。
  targets: PriceTarget[]
}

// --- 代理 ---

export type ProxyScheme = 'http' | 'https' | 'socks5' | 'socks5h'
// AccountProxy 是账号绑定的代理（不含地址和密码）。
export interface AccountProxy {
  id: number
  name: string
  egress_ip: string
  egress_country: string
  egress_region: string
  egress_city: string
  check_error?: string
  // status 为 disabled 时这个账号暂停调度。
  status: 'enabled' | 'disabled'
}
// Proxy 是管理端看到的代理，不含密码。egress_* 是最近一次测试拿到的出口（国家为两位代码，地区、城市、运营商
// 来自 ipinfo，退回 Cloudflare 时为空）；connect_ms 是服务器和代理建立 TCP 连接的耗时（到代理），
// latency_ms 是经代理连上上游后复用连接的往返（到上游，不含建连和握手），0 表示没测出来（上游适配没给测延迟的地址时不测）；
// check_error 是最近一次测试的失败原因；prev_egress_ip、egress_changed_at 是出口变化前的 IP 和变化时间。
// 停用（status 为 disabled）的代理不参与自动分配，绑定它的账号暂停调度。
export interface Proxy {
  id: number
  name: string
  scheme: ProxyScheme
  host: string
  username?: string
  status: 'enabled' | 'disabled'
  egress_ip: string
  egress_country: string
  egress_region: string
  egress_city: string
  egress_org: string
  // timezone 是手动指定的时区（空表示跟随出口），egress_timezone 是测试时测出的出口时区（取不到时为空）。
  timezone: string
  egress_timezone: string
  connect_ms: number
  latency_ms: number
  prev_egress_ip?: string
  egress_changed_at: number
  checked_at: number
  check_error?: string
  accounts: { id: number; email: string }[]
  created_at: number
}
// TrafficBytes 是上行（发出）、下行（收到）的字节数。
export interface TrafficBytes {
  up: number
  down: number
}
// ProxyTraffic 是一个代理的流量：今日、本期、累计。本期从 period_start 起：每月 cycle_day 号零点（那个月没有这一天时用
// 月底），之后手动重置过（reset_at，0 为没有）就从重置时起。日期按请求里的时区（浏览器的）算。
export interface ProxyTraffic {
  proxy_id: number
  today: TrafficBytes
  period: TrafficBytes
  period_start: number
  total: TrafficBytes
  cycle_day: number
  reset_at: number
}
// TrafficDay 是一天的流量，start 是这一天的零点（Unix 毫秒）。
export interface TrafficDay extends TrafficBytes {
  start: number
}
export interface ProxyAddResult {
  line: string
  status: 'added' | 'duplicate' | 'invalid'
  message?: string
  id?: number
}
// ProxyChoice 是添加账号、批量分配时选的代理：auto 自动分配空闲代理，none 直连，proxy 用 proxy_id。
export interface ProxyChoice {
  mode: 'auto' | 'none' | 'proxy'
  proxy_id?: number
}

// --- 数据 ---

// RetentionView 是用量记录的保留设置和现状：records 条数、oldest_at 最早一条（Unix 毫秒，没有记录为 0）、
// expired 超过保留期待清理的条数、db_bytes 数据库文件（含 WAL）大小、last 最近一次清理、running 正在清理。
export interface RetentionSettings {
  enabled: boolean
  days: number
}
export interface PurgeResult {
  at: number
  days: number
  deleted: number
  duration_ms: number
  manual: boolean
  error?: string
}
// RequestCaptureView 是"保存失败请求的正文"：开关、已存的条数和占用（压缩后），以及条数、占用、每分钟的上限。
export interface RequestCaptureView {
  settings: { enabled: boolean }
  count: number
  bytes: number
  max_count: number
  max_bytes: number
  per_minute: number
}
export interface RetentionView {
  settings: RetentionSettings
  records: number
  oldest_at: number
  expired: number
  db_bytes: number
  last: PurgeResult | null
  running: boolean
}

// 告警通知（设置 → 通知）。
export type NotifyChannelType = 'webhook' | 'dingtalk' | 'feishu' | 'wecom' | 'telegram'
// NotifyEvent 是可通知的事件，也是 NotifySettings.events 的键。
export type NotifyEvent =
  | 'account_banned'
  | 'token_invalid'
  | 'no_account'
  | 'pool_pause'
  | 'proxy_failed'
  | 'new_version'
  | 'disk_low'
  | 'quota_account'
  | 'quota_pool'
  | 'plan_expiring'
  | 'plan_expired'
  | 'reset_credit'
  | 'model_reroute'
// NotifySettings 是通知设置：各事件开关、实例名称（写进每条通知，区分多套部署）、显示时间用的时区（保存时取浏览器时区）。
export interface NotifySettings {
  events: Partial<Record<NotifyEvent, boolean>>
  instance: string
  timezone: string
  // quota_levels 是额度告警线：额度用掉的百分比（按账号最紧的额度窗口，1～100，从小到大，最多 5 个）。
  quota_levels: number[]
  // plan_expiring_days 是订阅到期前几天发"订阅快到期"（1～30）。
  plan_expiring_days: number
}
export interface NotifySettingsResponse {
  settings: NotifySettings
  defaults?: NotifySettings
}
// NotifyChannel 是通知渠道。Webhook 地址、密钥、Bot Token 不回显：hint 是目标说明（主机名和地址末 4 位，或 Chat ID），
// has_secret 表示设了加签/签名密钥；last_error 为空且 last_sent_at 不为 0 表示最近一次发送成功。
export interface NotifyChannel {
  id: number
  name: string
  type: NotifyChannelType
  enabled: boolean
  hint: string
  has_secret: boolean
  chat_id?: string
  last_sent_at: number
  last_error: string
  created_at: number
}

// 运维页（/api/admin/ops/*）。体检结论：正常、提示（不影响服务）、警告、错误；名称和"去处理"的链接按 id 由前端给（见 lib/ops.ts）。
export type OpsCheckLevel = 'ok' | 'info' | 'warn' | 'error'
export interface OpsCheck {
  id: string
  level: OpsCheckLevel
  detail: string
}
export interface OpsChecksView {
  checks: OpsCheck[]
}
// 进程、主机、cgroup 限额、磁盘的指标。读不到的为 null（页面显示"不可用"），非 Linux 没有 host 和 limits。
export interface OpsProcess {
  cpu_percent: number | null
  rss: number | null
  go_bytes: number
  heap_bytes: number
  goroutines: number
  gc_cycles: number
  fds: number | null
  fd_limit: number | null
  cores: number
}
export interface OpsHost {
  cpus: number
  cpu_percent: number | null
  load: [number, number, number]
  mem_total: number
  mem_available: number
  swap_total: number
  swap_free: number
}
export interface OpsLimits {
  mem_limit: number | null
  mem_used: number | null
  cpu_limit: number | null
}
export interface OpsDisk {
  path: string
  total: number
  avail: number
}
export interface OpsMetrics {
  at: number
  process: OpsProcess
  host?: OpsHost
  limits?: OpsLimits
  disk?: OpsDisk
}
// OpsPoint 是趋势图的一个点：进程 CPU、主机 CPU（百分比，第一次采样或读不到时为 null）和进程内存（字节）。
export interface OpsPoint {
  at: number
  cpu: number | null
  host_cpu: number | null
  mem: number
}
export interface OpsService {
  version: string
  base_version?: string
  deployment: 'docker' | 'systemd' | 'binary'
  started_at: number
  go_version: string
  os: string
  arch: string
  pid: number
  data_dir: string
  addrs: string[]
  gomaxprocs: number
}
// OpsStorage 是状态页"存储"卡片的数据：数据库文件（含预写日志）、用量记录条数和保留设置、升级前备份的合计（没有为 0）、
// 加密密钥是不是数据目录里的 codex2api.key（否则来自环境变量）。磁盘容量在 metrics.disk。
export interface OpsStorage {
  db_bytes: number
  usage_records: number
  retention: RetentionSettings
  backup_bytes: number
  key_file: boolean
}
export interface OpsStatus {
  checks: OpsCheck[]
  service: OpsService
  storage: OpsStorage
  metrics: OpsMetrics
  history: OpsPoint[]
  sample_interval_ms: number
}

// OpsTask 是一个后台任务的运行情况（启动以来，只在内存里）。时间是 Unix 毫秒，没有时为 0。
export interface OpsTask {
  name: string
  interval_ms: number
  disabled?: string
  running: boolean
  last_at: number
  last_duration_ms: number
  last_error?: string
  last_note?: string
  last_ok_at: number
  next_at: number
  runs: number
  failures: number
  streak: number
  can_run: boolean
}
export interface OpsTasksView {
  tasks: OpsTask[]
}
