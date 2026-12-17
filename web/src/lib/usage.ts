import type { FailureSource, UsageAffinity, UsageImage, UsageRecord, UsageTransport } from '@/api/client'
import { fmtBytes, fmtNum } from '@/lib/utils'

// 用量和冷却里的结果分类对应的中文名：后端 upstream.Kind（上游错误的通用分类），加上 success、transport，
// 以及没拿到上游响应的失败（relay 的 Kind* 常量）和流式中途断开，最后是 Codex 适配特有的分类（codex.Kind*）。
// 不认识的分类原样显示。
export const resultLabels: Record<string, string> = {
  success: '成功',
  transport: '连接失败',
  proxy: '代理故障',
  unauthorized: '凭据失效',
  tos_violation: '账号被停用',
  forbidden: '无权访问',
  quota_exhausted: '额度耗尽',
  rate_limit: '限流',
  model_capacity: '容量不足',
  server_error: '上游 5xx',
  client_error: '请求错误',
  invalid_request: '请求格式不对',
  request_too_large: '请求体太大',
  input_too_large: '输入超长',
  no_account: '无可用账号',
  model_not_found: '模型不存在',
  canceled: '客户端取消',
  key_quota: '密钥额度用完',
  key_concurrency: '密钥并发已满',
  key_rate: '密钥请求频率超限',
  model_not_allowed: '密钥不允许该模型',
  stream_idle: '流式空闲超时',
  pool_paused: '号池暂停',
  model_unsupported: '账号不支持该模型',
  identity_verification: '需要身份验证',
  cloudflare_challenge: 'Cloudflare 拦截',
  model_rerouted: '被换模型',
}

// 上游删掉推理的原因（UsageDetail.reasoning_removed 的键）对应的中文名，不认识的原样显示。
export const reasoningRemovedLabels: Record<string, string> = {
  model_mismatch: '换了模型',
  organization_mismatch: '换了组织',
  end_user_mismatch: '换了用户',
  prefix_mismatch: '前文对不上',
  turn_boundary: '跨轮次',
  unknown: '没写原因',
}

// servedOther 判断上游把请求换成了别的模型：上游报了实际模型，且和发出的不同（不分大小写）。
export function servedOther(r: UsageRecord): boolean {
  return !!r.upstream_model && r.upstream_model.toLowerCase() !== r.resolved_model.toLowerCase()
}

// reasoningRemovedText 是上游删掉的推理的说明，如"换了模型 2 条、跨轮次 1 条"；没删时为空串。
export function reasoningRemovedText(removed?: Record<string, number>): string {
  if (!removed) return ''
  return Object.entries(removed)
    .filter(([, n]) => n > 0)
    .map(([reason, n]) => `${reasoningRemovedLabels[reason] ?? reason} ${n} 条`)
    .join('、')
}

// 失败来源：状态列在状态码前标出错误是谁给的（label），悬停说明里写全（hint）。
export const sourceLabels: Record<FailureSource, string> = { upstream: '上游', gateway: '网关', network: '网络', client: '客户端' }
export const sourceHints: Record<FailureSource, string> = {
  upstream: '上游返回错误',
  gateway: '网关拦截或中止',
  network: '连不上上游',
  client: '客户端在拿到结果前断开',
}

export function resultLabel(kind: string): string {
  return resultLabels[kind] ?? kind
}

// User-Agent 的第一段（产品名/版本），如 "Python-urllib/3.15"；表格里放不下整串。
export function uaShort(ua: string): string {
  return ua.trim().split(/\s+/)[0] ?? ''
}

// 推理强度：档位原样显示；Codex 的 persistent 档位在请求里写作 disabled（官方 CLI 的写法），按 persistent 显示；
// "budget:N" 显示为思考预算。
export function reasoningText(v: string): string {
  if (v === 'disabled') return 'persistent'
  if (!v.startsWith('budget:')) return v
  const n = Number(v.slice('budget:'.length))
  if (n < 0) return '动态'
  return n === 0 ? '不思考' : `预算 ${n.toLocaleString()}`
}
// 推理强度的颜色：none、minimal、low 灰，medium 到 max 依次蓝、紫、橙、玫红；persistent（请求里写作 disabled）和 ultra
// 是长时间工作、自动分派这类特殊模式，不在强弱顺序里，用青色。
const toneMuted = 'border-border text-muted-foreground'
const toneSpecial = 'border-teal-500/30 bg-teal-500/10 text-teal-700 dark:text-teal-300'
const reasoningTones: Record<string, string> = {
  none: toneMuted,
  minimal: toneMuted,
  low: toneMuted,
  medium: 'border-sky-500/30 bg-sky-500/10 text-sky-700 dark:text-sky-300',
  high: 'border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300',
  xhigh: 'border-orange-500/30 bg-orange-500/10 text-orange-700 dark:text-orange-300',
  max: 'border-rose-500/30 bg-rose-500/10 text-rose-700 dark:text-rose-300',
  ultra: toneSpecial,
  persistent: toneSpecial,
  disabled: toneSpecial,
}
export function reasoningClass(v: string): string {
  return reasoningTones[v] ?? 'border-border text-foreground'
}

export function isOK(code: number): boolean {
  return code >= 200 && code < 300
}

// 快、一般、慢三档的颜色，速率和首字（见 waitOf）共用。
const toneFast = 'text-emerald-700 dark:text-emerald-400'
const toneFair = 'text-amber-700 dark:text-amber-400'
const toneSlow = 'text-red-600 dark:text-red-400'

// 首字 = 从网关收到请求到上游开始响应（HTTP 的响应头、WebSocket 的第一个事件），含排队、选号和建连，不含模型思考和
// 生成，流式、非流式都有。新记录的 first_token_ms 就是它；老记录的 first_token_ms 是第一个输出（只有流式有），
// 先用详情里记的上游响应时间，两者都没有（没发到上游）时为 null。
export function firstTokenOf(r: UsageRecord): number | null {
  return r.detail?.timings?.header_ms ?? r.first_token_ms ?? null
}

// 速率 = (输出 + 推理) ÷ 生成用时，生成用时 = 总耗时 − 首字：上游开始响应以后每秒的输出（含思考），不含排队、建连和
// 上游开始响应前的等待。首字在生成开始前就到（不是第一个输出），上游把流式回复憋到最后一起发时分母也不会只剩几毫秒。
// 没有首字（没发到上游的老记录）时用总耗时。按快慢上色：≥ 30 tok/s 绿，10～30 橙，< 10 红。输出加推理不足 20 个
// token 时不评价（输出太短，速率主要被固定开销拉低），显示灰色。出错、没有输出或生图时不算。ms 是分母。
const rateFast = 30
const rateSlow = 10
const rateMinTokens = 20
// fmtTokRate 是速率的写法：100 以上取整，以下保留一位小数；fmtRateValue 只有数字，给表头已写明单位的地方用。
export function fmtRateValue(v: number): string {
  return v >= 100 ? String(Math.round(v)) : v.toFixed(1)
}
export function fmtTokRate(v: number): string {
  return `${fmtRateValue(v)} tok/s`
}

export interface Rate {
  text: string
  tone: string
  note: string
  ms: number
}
export function rateOf(r: UsageRecord): Rate {
  const tokens = r.output_tokens + (r.thoughts_tokens ?? 0)
  const first = firstTokenOf(r)
  const ms = first != null && r.latency_ms > first ? r.latency_ms - first : r.latency_ms
  // 生图的输出是图片，按 token 算的速率没有意义。
  if (!isOK(r.status_code) || tokens <= 0 || ms <= 0 || r.protocol === 'openai_images') return { text: '—', tone: 'text-muted-foreground', note: '', ms }
  const v = (tokens / ms) * 1000
  const text = fmtTokRate(v)
  if (tokens < rateMinTokens) return { text, tone: 'text-muted-foreground', note: `输出太少（${tokens} 个 token），速率不具参考性`, ms }
  if (v >= rateFast) return { text, tone: toneFast, note: `快（≥ ${rateFast} tok/s）`, ms }
  if (v >= rateSlow) return { text, tone: toneFair, note: `一般（${rateSlow}～${rateFast} tok/s）`, ms }
  return { text, tone: toneSlow, note: `慢（< ${rateSlow} tok/s）`, ms }
}

// 首字按快慢上色：≤ 2 秒绿，2～5 秒橙，> 5 秒红。只看成功的请求（生图除外），其余 tone 为空、不上色；总耗时主要看
// 输出长短，由速率评价，不上色。
const waitFast = 2_000
const waitSlow = 5_000
export interface Wait {
  tone: string
  note: string
}
export function waitOf(r: UsageRecord): Wait {
  const ms = firstTokenOf(r)
  // 生图本来就要几十秒，不按快慢上色。
  if (ms == null || !isOK(r.status_code) || r.protocol === 'openai_images') return { tone: '', note: '' }
  if (ms <= waitFast) return { tone: toneFast, note: '快（≤ 2 秒）' }
  if (ms <= waitSlow) return { tone: toneFair, note: '一般（2～5 秒）' }
  return { tone: toneSlow, note: '慢（> 5 秒）' }
}

// 管理端发起的请求记进用量时用不大于 0 的保留密钥 ID（真实的 Key 从 1 开始）：0 是账号检测，-1 是降智检测。
// 概览的统计不算它们，用量页按密钥筛选时能单独列出来。
export const QUIZ_KEY_ID = -1
export const adminKeys = [
  { id: 0, name: '账号检测' },
  { id: QUIZ_KEY_ID, name: '降智检测' },
]
export const adminKeyName = (id: number) => adminKeys.find((k) => k.id === id)?.name ?? ''

// 生图请求的种类和参数取值的叫法，其余照原样显示。
const imageOps: Record<string, string> = { generation: '生图', edit: '改图' }
const imageValues: Record<string, string> = { auto: '自动', low: '低', medium: '中', high: '高', transparent: '透明', opaque: '不透明' }
// imageValue 是参数取值的写法：尺寸写成 1024×1024，格式大写，其余按 imageValues。
function imageValue(v: string): string {
  if (/^\d+x\d+$/.test(v)) return v.replace('x', '×')
  if (/^(png|jpe?g|webp|gif)$/i.test(v)) return v.toUpperCase()
  return imageValues[v] ?? v
}
// imageFields 是生图请求的参数和结果，Token 悬浮窗和详情共用：种类（改图带输入的张数、遮罩）、提示词字数、尺寸、质量、背景、
// 格式（请求写的和上游实际用的不同时写成"请求 → 实际"）、张数、返回图片的大小。
export function imageFields(im: UsageImage): { label: string; value: string; muted?: string }[] {
  const param = (label: string, asked?: string, served?: string) => {
    if (!asked && !served) return []
    const value = asked && served && asked !== served ? `${imageValue(asked)} → ${imageValue(served)}` : imageValue((served || asked)!)
    return [{ label, value, muted: label === '格式' && im.frames ? `${im.frames} 帧` : undefined }]
  }
  const inputs = [im.inputs ? `输入 ${im.inputs} 张` : '', im.mask ? '带遮罩' : ''].filter(Boolean).join(' · ')
  const count = im.returned
    ? [{ label: '张数', value: `${im.returned} 张`, muted: im.n && im.n !== im.returned ? `请求 ${im.n} 张` : undefined }]
    : im.n
      ? [{ label: '张数', value: `${im.n} 张`, muted: '请求的' }]
      : []
  return [
    { label: '操作', value: imageOps[im.op] ?? im.op, muted: inputs || undefined },
    { label: '提示词', value: `${fmtNum(im.prompt_chars)} 字` },
    ...param('尺寸', im.size, im.served_size),
    ...param('质量', im.quality, im.served_quality),
    ...param('背景', im.background, im.served_background),
    ...param('格式', im.format, im.served_format),
    ...count,
    ...(im.bytes ? [{ label: '图片大小', value: fmtBytes(im.bytes) }] : []),
  ]
}

// 会话粘性换号的原因（原账号这次为什么不能接）。临时借号时原账号很快能恢复，改绑时恢复不了。
const affinityReasons: Record<string, string> = {
  unavailable: '原账号不可用（停用、删除、代理停用，或不支持这个模型）',
  failed: '原账号这次请求失败，换号重试',
  paused: '原账号的代理连不上',
  cooldown: '原账号这个模型在冷却',
  busy: '原账号并发已满',
  low_quota: '原账号这个模型的额度低于避让阈值',
  quota_cap: '原账号的额度用到了调度上限',
  quota_exhausted: '原账号的套餐额度用完了',
}

// 结束原因：stop_reason 是 Responses 的结束状态（completed、incomplete），没完成时 upstream_stop_reason 是原因。
// label 是详情里的写法；short、hint 只有回复不完整时有，是列表上标出的小字和悬停说明。
interface StopReason {
  label: string
  short?: string
  hint?: string
}
const incompleteReasons: Record<string, StopReason> = {
  max_output_tokens: { label: '达到输出上限', short: '截断', hint: '输出到了 max_output_tokens 上限，回复不完整' },
  content_filter: { label: '内容过滤', short: '过滤', hint: '上游内容过滤，回复不完整' },
}

// stopReasonInfo 返回结束原因的写法，没记（失败的请求）时为 undefined；不认识的值原样显示。
export function stopReasonInfo(status?: string, reason?: string): StopReason | undefined {
  if (!status) return undefined
  if (status === 'completed') return { label: '正常结束' }
  if (status === 'incomplete') return incompleteReasons[reason ?? ''] ?? { label: '回复不完整', short: '不完整', hint: '上游没有生成完整的回复' }
  return { label: status }
}

// stopReasonRaw 是结束原因的原值：结束状态，没完成时带上原因。
export function stopReasonRaw(status?: string, reason?: string): string {
  return [status, reason].filter(Boolean).join(' · ')
}

// 会话粘性按什么认的对话。
const affinitySources: Record<string, string> = {
  claude_code: '按 Claude Code 会话',
  claude_code_agent: '按 Claude Code 子代理',
  header: '按 X-Session-Id',
  prompt_cache_key: '按 prompt_cache_key',
  codex_turn: '按 Codex 生图的会话',
  codex_subagent: '按 Codex 子代理的主对话',
  content: '按对话开头的内容',
}

// protocolLabel、protocolPath 是用量记录的接口（入站协议）的短名和路径；认不出的按 Responses（库里的默认值）。
const protocols: Record<string, { label: string; path: string }> = {
  openai_responses: { label: 'Responses', path: '/v1/responses' },
  openai: { label: 'Chat', path: '/v1/chat/completions' },
  anthropic: { label: 'Anthropic', path: '/v1/messages' },
  openai_images: { label: 'Images', path: '/v1/images' },
}
export function protocolLabel(p: string): string {
  return (protocols[p] ?? protocols.openai_responses!).label
}
export function protocolPath(p: string): string {
  return (protocols[p] ?? protocols.openai_responses!).path
}

// clientWS 表示客户端经 WebSocket 连进来（这样的请求都是流式的，列表里用"ws"代替"流"标签）。
export function clientWS(r: UsageRecord): boolean {
  return r.detail?.transport?.client === 'websocket'
}

// upstreamWSText 是上游走 WebSocket 时的补充说明：连接是复用的还是新建的，发的是新增内容还是完整对话。
export function upstreamWSText(t: UsageTransport): string {
  return `${t.reused ? '复用连接' : '新建连接'} · ${t.incremental ? '只发新增内容' : '发完整对话'}`
}

// affinityText 是用量详情里"会话"一行：沿用绑定的账号、临时借号或改绑（原因）、新对话；灰色补充原账号和认对话的依据。
export function affinityText(a: UsageAffinity): { value: string; muted?: string } {
  const source = a.source ? affinitySources[a.source] : undefined
  if (a.result === 'hit') return { value: '沿用绑定的账号', muted: source }
  if (a.result === 'new') return { value: '新对话', muted: source }
  const from = a.from_account || (a.from_account_id ? `#${a.from_account_id}` : '')
  const muted = [from ? `原 ${from}` : '', source ?? ''].filter(Boolean).join(' · ')
  const reason = affinityReasons[a.reason ?? ''] ?? '原账号不能接'
  if (a.result === 'diverted') return { value: `临时借号：${reason}`, muted: [muted, '之后仍用原账号'].filter(Boolean).join(' · ') }
  return { value: `换号并改绑：${reason}`, muted: muted || undefined }
}
