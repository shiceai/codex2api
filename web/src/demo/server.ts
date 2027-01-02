// 演示模式的模拟后端：演示站是纯静态站点，没有服务器，管理端的 /api/admin 请求都在浏览器里由这里应答
// （api/client.ts 只在 vite --mode demo 构建时动态加载本模块，正式构建不包含）。
//
// 模型目录、价格表是快照（catalog.json，用 scripts/demo-catalog.mjs 从运行中的服务更新）；账号、Key、代理、用量都是
// 编造的：邮箱用保留域名 example.com，IP 用文档专用网段，运营商用文档专用 ASN。改动只留在内存里，刷新页面恢复。
import catalogJson from './catalog.json'
import type {
  ProxyTraffic,
  TrafficBytes,
  TrafficDay,
  Account,
  AccountGroup,
  AccountList,
  AccountState,
  AccountUsage,
  AccountStats,
  ApiKey,
  AutoReset,
  ClientProfile,
  Concurrency,
  ClientProfiles,
  ApiKeySettings,
  Cooldown,
  HealthBucket,
  HourlyUsage,
  ImportResult,
  KeyModelStat,
  Live,
  Metering,
  MeteringView,
  ModelInfo,
  ModelStat,
  FailureSource,
  NotifyChannel,
  NotifyChannelType,
  NotifySettings,
  NotifySettingsResponse,
  OpsCheck,
  OpsPoint,
  OpsStatus,
  OpsTask,
  Overview,
  PlanInfo,
  PoolStatus,
  Price,
  PriceBand,
  ResetCredit,
  ResetOutcome,
  PriceBandName,
  PriceEntry,
  PriceRates,
  PriceRow,
  PriceSource,
  PricesView,
  ProbeResult,
  Proxy,
  ProxyAddResult,
  ProxyScheme,
  QuotaForecast,
  QuotaWindow,
  QuizJob,
  QuizQuestion,
  QuizResult,
  RetentionSettings,
  RetentionView,
  UsageRequestSummary,
  UsageSummary,
  UsageTotals,
  Scheduling,
  SchedulingResponse,
  SystemView,
  UsageAttempt,
  UsageCost,
  UsageLog,
  UsageRecord,
  Warmup,
  WarmupResponse,
  WarmupState,
} from '@/api/client'
import { upstreamAccount } from '@/lib/brand'
import { bandOf, bandOrder, cacheRates, effectiveBand, refOf } from '@/lib/cost'
import { planExhausted } from '@/lib/quota'

export const DEMO_PASSWORD = 'demo'

export interface DemoResponse {
  status: number
  data: unknown
}

interface Catalog {
  models: ModelInfo[]
  prices: PricesView
  model_names: { models: string[]; families: string[] }
}
// JSON 里的字符串推断不出 'official' 这类字面量类型，这里按接口类型转一下；快照由脚本从真实接口生成，结构一致。
const catalog = catalogJson as unknown as Catalog

const MIN = 60_000
const HOUR = 60 * MIN
const DAY = 24 * HOUR
const start = Date.now()

// 固定种子的伪随机数：每次打开演示站看到的数据一样（时间相对于打开的时刻）。
function mulberry32(seed: number) {
  return () => {
    seed |= 0
    seed = (seed + 0x6d2b79f5) | 0
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed)
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}
const rand = mulberry32(20261125)
const between = (lo: number, hi: number) => lo + Math.floor(rand() * (hi - lo + 1))
function weighted<T>(items: [T, number][]): T {
  let r = rand() * items.reduce((s, [, w]) => s + w, 0)
  for (const [v, w] of items) if ((r -= w) < 0) return v
  return items[items.length - 1][0]
}
const hex = (n: number) => Array.from({ length: n }, () => between(0, 15).toString(16)).join('')

const uuid = () => `${hex(8)}-${hex(4)}-4${hex(3)}-${'89ab'[between(0, 3)]}${hex(3)}-${hex(12)}`

// catalogId 返回目录里对应的模型 ID（不分大小写，同服务端号池按 ID 找模型），没有时为 undefined。
const catalogId = (id: string) => catalog.models.find((m) => m.id.toLowerCase() === id.trim().toLowerCase())?.id
const inCatalog = (id: string) => !!catalogId(id)

// --- 代理 ---

interface DemoProxy extends Omit<Proxy, 'accounts'> {}
let proxies: DemoProxy[] = [
  {
    id: 1, name: '美西 1', scheme: 'socks5h', host: '203.0.113.10:1080', username: 'demo', status: 'enabled',
    egress_ip: '203.0.113.10', egress_country: 'US', egress_region: 'California', egress_city: 'San Jose',
    egress_org: 'AS64500 Example Networks', timezone: '', egress_timezone: 'America/Los_Angeles', connect_ms: 48, latency_ms: 63,
    egress_changed_at: 0, checked_at: start - 2 * HOUR, created_at: start - 6 * DAY,
  },
  {
    id: 2, name: '东京 1', scheme: 'http', host: '198.51.100.20:8080', status: 'enabled',
    egress_ip: '198.51.100.20', egress_country: 'JP', egress_region: 'Tokyo', egress_city: 'Tokyo',
    egress_org: 'AS64501 Example Cloud', timezone: 'Asia/Tokyo', egress_timezone: 'Asia/Tokyo', connect_ms: 112, latency_ms: 121,
    prev_egress_ip: '198.51.100.19', egress_changed_at: start - DAY,
    checked_at: start - 2 * HOUR, created_at: start - 6 * DAY,
  },
  {
    id: 3, name: '新加坡 1', scheme: 'socks5', host: '192.0.2.30:1080', status: 'disabled',
    egress_ip: '', egress_country: '', egress_region: '', egress_city: '', egress_org: '', timezone: '', egress_timezone: '', connect_ms: 0,
    latency_ms: 0, egress_changed_at: 0,
    checked_at: start - 3 * HOUR, check_error: 'proxyconnect tcp: dial tcp 192.0.2.30:1080: i/o timeout', created_at: start - 2 * DAY,
  },
]
let nextProxyId = 4

// --- 代理流量 ---

// 每个能用的代理从添加起每小时有一份流量：白天多、夜里少，上行约为下行的三分之一。查询时补到当前小时。
// 重置日、手动重置同服务端（见 internal/server/proxy_traffic.go），日期按浏览器的时区。
interface DemoTraffic {
  cycle_day: number
  reset_at: number
  reset: TrafficBytes // 手动重置那一小时里重置前已记的
  hours: Map<number, TrafficBytes>
  next: number // 下一个要补的小时
}
const demoTraffic = new Map<number, DemoTraffic>()
const floorHour = (ms: number) => Math.floor(ms / HOUR) * HOUR
function trafficOf(p: DemoProxy): DemoTraffic {
  let t = demoTraffic.get(p.id)
  if (!t) {
    t = { cycle_day: 1, reset_at: 0, reset: { up: 0, down: 0 }, hours: new Map(), next: floorHour(p.created_at) }
    demoTraffic.set(p.id, t)
  }
  for (const now = floorHour(Date.now()); t.next <= now; t.next += HOUR) {
    if (p.status !== 'enabled' || p.check_error) continue
    const h = new Date(t.next).getHours()
    const busy = 0.25 + 0.75 * Math.max(0, Math.sin(((h - 6) / 24) * 2 * Math.PI))
    const down = Math.round(between(8, 40) * 1024 * 1024 * busy)
    t.hours.set(t.next, { up: Math.round(down * (0.25 + Math.random() * 0.15)), down })
  }
  return t
}
// demoMonthDay 是某月 day 号零点（本地），那个月没有这一天时用月底；m 可以越界。
function demoMonthDay(y: number, m: number, day: number): number {
  const last = new Date(y, m + 1, 0).getDate()
  return new Date(y, m, Math.min(day, last)).getTime()
}
function demoPeriodStart(t: DemoTraffic): number {
  const now = new Date()
  let s = demoMonthDay(now.getFullYear(), now.getMonth(), t.cycle_day)
  if (s > now.getTime()) s = demoMonthDay(now.getFullYear(), now.getMonth() - 1, t.cycle_day)
  return Math.max(s, t.reset_at)
}
function proxyTraffic(p: DemoProxy): ProxyTraffic {
  const t = trafficOf(p)
  const today = new Date().setHours(0, 0, 0, 0)
  const periodStart = demoPeriodStart(t)
  const manual = t.reset_at > 0 && periodStart === t.reset_at
  const v: ProxyTraffic = {
    proxy_id: p.id, today: { up: 0, down: 0 }, period: manual ? { up: -t.reset.up, down: -t.reset.down } : { up: 0, down: 0 },
    period_start: periodStart, total: { up: 0, down: 0 }, cycle_day: t.cycle_day, reset_at: t.reset_at,
  }
  const add = (a: TrafficBytes, b: TrafficBytes) => {
    a.up += b.up
    a.down += b.down
  }
  for (const [h, b] of t.hours) {
    add(v.total, b)
    if (h >= floorHour(today)) add(v.today, b)
    if (h >= floorHour(periodStart)) add(v.period, b)
  }
  return v
}
function trafficDays(p: DemoProxy, n: number): TrafficDay[] {
  const t = trafficOf(p)
  const first = new Date()
  first.setHours(0, 0, 0, 0)
  first.setDate(first.getDate() - n + 1)
  return Array.from({ length: n }, (_, i) => {
    const s = new Date(first.getFullYear(), first.getMonth(), first.getDate() + i).getTime()
    const e = new Date(first.getFullYear(), first.getMonth(), first.getDate() + i + 1).getTime()
    const day: TrafficDay = { start: s, up: 0, down: 0 }
    for (const [h, b] of t.hours) {
      if (h >= s && h < e) {
        day.up += b.up
        day.down += b.down
      }
    }
    return day
  })
}

// --- 账号 ---

interface DemoAccount extends Omit<Account, 'proxy' | 'in_flight' | 'model_count' | 'state' | 'quota_capped' | 'on_credits'> {
  proxy_id: number
}
// 停用原因，同服务端 relay.ReasonUnauthorized、relay.ReasonSuspended。
const REASON_UNAUTHORIZED = '凭据无效或已失效'
const REASON_SUSPENDED = '账号被上游停用（suspended）'
// quota 是一份额度快照：5 小时和每周两个窗口的剩余比例，各自在窗口内的某个时刻重置。
function quota(fiveHour: number, weekly: number): { quota: QuotaWindow[]; quota_refreshed_at: number } {
  return {
    quota: [
      { name: '5 小时', remaining: fiveHour, reset_at: start + between(20, 280) * MIN, period_ms: 5 * HOUR },
      { name: '每周', remaining: weekly, reset_at: start + between(1, 6) * DAY + between(0, 23) * HOUR, period_ms: 7 * DAY },
    ],
    quota_refreshed_at: start - between(3, 14) * MIN,
  }
}
function newAccount(id: number, email: string, name: string, proxyId: number, extra: Partial<DemoAccount> = {}): DemoAccount {
  return {
    id, email, name, hint: `${hex(4)}…${hex(4)}`, plan: 'Plus', tier: 'plus', plan_expires_at: start + between(10, 28) * DAY, status: 'enabled',
    max_concurrency: 0, cooldowns: [], models: catalog.models, models_refreshed_at: start - between(2, 14) * MIN,
    proxy_id: proxyId, proxy_paused_until: 0, ...quota(between(40, 95) / 100, between(30, 90) / 100), synced_at: start - between(1, 5) * DAY,
    created_at: start - between(5, 9) * DAY, group_id: 0, tags: [], quota_settings: {}, profile: '', reset_credits: 0, auto_reset_credits: '',
    credits: null, use_credits: false, ...extra,
  }
}
let accounts: DemoAccount[] = [
  // 有两张额度重置卡（账号详情里能使用）
  // 还有付费点数，余额用完了（额度里显示"没有可用点数"）
  newAccount(1, 'alice@example.com', 'Alice', 1, {
    group_id: 1, tags: ['主力', '美国'], plan: 'Pro 100', tier: 'pro100', ...quota(0.82, 0.64), reset_credits: 2, credits: { usable: false, balance: '0' },
  }),
  newAccount(2, 'bob@example.com', 'Bob', 2, {
    group_id: 1, tags: ['主力'], ...quota(0.55, 0.71),
    max_concurrency: 5,
    profile: 'windows-cli',
    // 订阅 3 天后到期：账号页标出"订阅 N 天后到期"
    plan_expires_at: start + 3 * DAY + 5 * HOUR,
    // Opus 限流：这个模型冷却几分钟，其它模型照常可用
    cooldowns: [{ model: 'gpt-5.6-terra', until: start + 4 * MIN, reason: 'rate_limit' }],
  }),
  // 刚导入的新号（上游没给邮箱，按凭据标识称呼）：打开"设置 → 预热节奏"后账号页显示预热进度
  newAccount(3, '', '', 0, {
    group_id: 2, tags: ['新号'], plan: 'Free', tier: 'free', plan_expires_at: 0, ...quota(0.97, 0.99), created_at: start - 40 * MIN, synced_at: start - 40 * MIN,
  }),
  // 额度快用完：5 小时窗口低于避让阈值，也到了调度上限（90%），到重置为止不派新请求
  // 5 小时窗口还设了重置后开窗：重置后没人用时自动发一条短请求开始计时
  // 还有一张 2 天后到期的重置卡，用掉后额度回满
  newAccount(4, 'dave@example.com', 'Dave', 3, {
    group_id: 2, tags: ['美国'], ...quota(0.06, 0.38), quota_settings: { '5 小时': { limit: 90, open_model: 'gpt-5.6-luna' } }, reset_credits: 1,
  }),
  // 停用：凭据失效、被上游停用（服务端的停用原因原文，概览的号池状态按它分类）
  newAccount(5, 'erin@example.com', 'Erin', 0, { status: 'disabled', disabled_reason: REASON_UNAUTHORIZED }),
  newAccount(6, 'frank@example.com', 'Frank', 0, { status: 'disabled', disabled_reason: REASON_SUSPENDED, tags: ['美国'] }),
  // 5 小时额度用完了，开了点数续用、点数能用：扣点数接着用（账号页标"扣点数"，用量里的请求标"点数"）；关掉后到重置为止不派
  newAccount(7, 'grace@example.com', 'Grace', 1, {
    tags: ['美国'], plan: 'Pro 100', tier: 'pro100', ...quota(0, 0.41), credits: { usable: true, balance: '38.25' }, use_credits: true,
  }),
]
let nextAccountId = 8

// --- 额度重置卡 ---

// resetCredits 是各账号的额度重置卡（账号的 reset_credits 是其中可用的张数）；resetKeys 是用过的幂等键。
const resetCredits = new Map<number, ResetCredit[]>([
  [1, [
    { id: 'demo-reset-1', status: 'available', title: 'Full reset (Monthly)', description: 'Thanks for using Codex!', granted_at: start - 6 * DAY, expires_at: start + 24 * DAY },
    { id: 'demo-reset-2', status: 'available', title: 'Full reset', description: '', granted_at: start - 2 * DAY, expires_at: 0 },
    { id: 'demo-reset-0', status: 'redeemed', title: 'Full reset (Monthly)', description: '', granted_at: start - 36 * DAY, expires_at: start - 6 * DAY },
  ]],
  [4, [{ id: 'demo-reset-4', status: 'available', title: 'Full reset (Monthly)', description: '', granted_at: start - 28 * DAY, expires_at: start + 2 * DAY }]],
])
const resetKeys = new Set<string>()

// --- 分组 ---

interface DemoGroup {
  id: number
  name: string
  created_at: number
}
let groups: DemoGroup[] = [
  { id: 1, name: '自用', created_at: start - 6 * DAY },
  { id: 2, name: '团队', created_at: start - 5 * DAY },
]
let nextGroupId = 3

// --- Key ---

interface DemoKey extends ApiKeySettings {
  id: number
  prefix: string
  status: string
  created_at: number
  last_used_at: number
}
let keys: DemoKey[] = [
  { id: 1, name: '自用', prefix: 'codex-8fK2', status: 'enabled', created_at: start - 8 * DAY, last_used_at: 0, expires_at: 0, token_limit: 0, token_period: '', allowed_models: [], group_ids: [], max_concurrency: 0, rpm: 0 },
  { id: 2, name: '团队共享', prefix: 'codex-Qw71', status: 'enabled', created_at: start - 7 * DAY, last_used_at: 0, expires_at: 0, token_limit: 2_000_000, token_period: 'day', allowed_models: ['gpt-*-luna'], group_ids: [2], max_concurrency: 4, rpm: 60 },
  { id: 3, name: '临时测试', prefix: 'codex-Zp03', status: 'enabled', created_at: start - 6 * DAY, last_used_at: 0, expires_at: start - 2 * DAY, token_limit: 0, token_period: '', allowed_models: [], group_ids: [], max_concurrency: 0, rpm: 0 },
]
let nextKeyId = 4

// --- 价格 ---

const prices: PricesView = structuredClone(catalog.prices)
// 快照里的同步时间是取快照的时刻，换成和后台任务列表一致的"5 小时前"
prices.status.attempt_at = start - 5 * HOUR
for (const src of prices.status.sources ?? []) src.success_at = start - 5 * HOUR
// DemoQuote 是查到的价格：价格对应的型号和来源、计价档位和这一档的单价。
interface DemoQuote {
  model: string
  source: PriceSource
  band: PriceBandName
  rates: PriceBand
}
// quoteRow 查价格表一行在一个档位上的价格（不跟按其他模型计价），每个档位手动价优先。
function quoteRow(row: PriceRow, band: PriceBandName): DemoQuote | null {
  if (refOf(row)) return null
  const eff = effectiveBand(row, band)
  const entry: PriceEntry | null = eff?.source === 'manual' ? row.manual : row.official
  return eff && entry ? { model: entry.model, source: entry.source, band, rates: eff.band } : null
}
// priceOf 同服务端查价：号池里的模型 ID（价格表每行的 ids）在请求的服务档位下的价格；按其他模型计价时用那个模型的
// 价格（只跟一层），快照里号池外的型号按官方价。
function priceOf(model: string, tier: string): DemoQuote | null {
  const row = prices.models.find((r) => r.model === model || r.ids.includes(model))
  const band = bandOf(tier)
  if (!row || !band) return null
  const ref = refOf(row)
  if (!ref) return quoteRow(row, band)
  const target = prices.models.find((r) => r.model === ref)
  if (target) return quoteRow(target, band)
  const rates = prices.targets.find((t) => t.model === ref)?.price[band]
  return rates ? { model: ref, source: 'official', band, rates } : null
}
// webSearchPrice 同服务端：官方价附带的联网搜索单价（各型号相同）。
const webSearchPrice = () => Math.max(0, ...prices.models.map((r) => r.official?.price.web_search ?? 0))
// effectivePrice 同服务端 Book.Effective：一行现在生效的价格（各档位手动价优先，附带联网搜索价），按其他模型计价的
// 和没有价格的为 null。
function effectivePrice(row: PriceRow): Price | null {
  if (refOf(row)) return null
  const p: Price = {}
  for (const b of bandOrder) {
    const eff = effectiveBand(row, b)
    if (eff) p[b] = eff.band
  }
  if (!Object.keys(p).length) return null
  const ws = webSearchPrice()
  return ws ? { ...p, web_search: ws } : p
}
// 快照里号池外有价格的型号（官方价），可参照的模型里除了号池的就是它们。
const outsideTargets = (prices.targets ?? []).filter((t) => !prices.models.some((r) => r.model === t.model))
// refreshRefs 改价后重算可参照的模型和各行参照的模型现在的价格（同服务端 pricesView）。
function refreshRefs() {
  const targets = new Map(outsideTargets.map((t) => [t.model, t.price]))
  for (const r of prices.models) {
    const p = effectivePrice(r)
    if (p) targets.set(r.model, p)
  }
  prices.targets = [...targets].map(([model, price]) => ({ model, price })).sort((a, b) => a.model.localeCompare(b.model))
  for (const r of prices.models) {
    const ref = refOf(r)
    const price = ref ? targets.get(ref) : undefined
    r.ref = price ? { model: ref, price } : null
  }
}
// 演示：官方没有价格的 codex-auto-review 按 gpt-5.6-luna 计价。
const reviewRow = prices.models.find((r) => r.model === 'codex-auto-review')
if (reviewRow && !reviewRow.manual) {
  reviewRow.manual = { model: reviewRow.model, source: 'manual', updated_at: start - 2 * DAY, price: { ref: 'gpt-5.6-luna' } }
}
refreshRefs()

// --- 用量 ---

// 演示用量里的模型：目录里的模型 ID，和 Anthropic 接口的客户端写的名字（经模型别名对到 Codex 模型）。
interface DemoModel {
  id: string
  alias: string
}
const demoModels = {
  main: { id: 'gpt-6-luna', alias: 'claude-sonnet-5-5' },
  large: { id: 'gpt-5.6-terra', alias: 'claude-opus-5-5' },
  small: { id: 'gpt-5.6-luna', alias: 'claude-haiku-5-5' },
} satisfies Record<string, DemoModel>
type ClientKind = 'claude_code' | 'codex' | 'cherry' | 'sdk' | 'openai' | 'curl'
const clients: Record<ClientKind, { ip: string; ua: string; weight: number; models: [DemoModel, number][] }> = {
  claude_code: {
    ip: '192.0.2.15', ua: 'claude-cli/2.1.334 (external, cli)', weight: 52,
    models: [[demoModels.main, 60], [demoModels.large, 25], [demoModels.small, 15]],
  },
  codex: {
    ip: '198.51.100.22', ua: 'codex_cli_rs/0.174.0 (Mac OS 15.5.0; arm64) iTerm.app/3.6.6', weight: 8,
    models: [[demoModels.main, 70], [demoModels.large, 30]],
  },
  cherry: {
    ip: '198.51.100.7', ua: 'CherryStudio/1.5.3', weight: 12,
    models: [[demoModels.main, 55], [demoModels.large, 25], [demoModels.small, 20]],
  },
  sdk: {
    ip: '192.0.2.27', ua: 'Anthropic/Python 0.72.0', weight: 12,
    models: [[demoModels.main, 50], [demoModels.small, 50]],
  },
  openai: {
    ip: '203.0.113.40', ua: 'OpenAI/Python 2.8.1', weight: 8,
    models: [[demoModels.main, 50], [demoModels.small, 25], [demoModels.large, 25]],
  },
  curl: { ip: '192.0.2.15', ua: 'curl/8.13.0', weight: 6, models: [[demoModels.main, 70], [demoModels.small, 30]] },
}

// 上游的错误响应（演示用的原文，格式同内置的模拟上游：{"error":{"code","message"}}）。
const upstreamErrors = {
  rateLimit: { status: 429, kind: 'rate_limit', reason: 'rate_limit_exceeded', message: 'Too many requests, slow down.' },
  capacity: { status: 429, kind: 'model_capacity', reason: 'server_overloaded', message: 'The model is overloaded.' },
  badRequest: { status: 400, kind: 'client_error', reason: 'invalid_request', message: 'Improperly formed request.' },
  server: { status: 500, kind: 'server_error', reason: 'server_error', message: 'Internal server error.' },
}
const rawOf = (e: { reason: string; message: string }) => JSON.stringify({ error: { code: e.reason, message: e.message } })

// demoTokens 编造一次请求的输入构成：上游自动缓存（同一前缀的请求读到缓存，写入不另报），长会话的客户端
// （Claude Code、Codex）大多读到上一轮的前缀，新会话只读到同一个 Key 下共享的系统提示和工具定义；OpenAI SDK 的多轮对话
// 部分读到缓存；其它客户端提示短，多半没有缓存。
function demoTokens(client: ClientKind, m: DemoModel): { prompt: number; cached: number; write: number; output: number } {
  const small = m === demoModels.small
  const output = small ? between(10, 300) : between(80, 2400)
  if ((client === 'claude_code' || client === 'codex') && !small) {
    const prompt = between(18_000, 160_000)
    const fresh = rand() < 0.12
    const cached = fresh ? Math.min(prompt - 2, between(8_000, 12_000)) : prompt - between(300, 6000)
    return { prompt, cached: cached - (cached % 128), write: 0, output }
  }
  if (client === 'openai' && !small && rand() < 0.6) {
    const prompt = between(1500, 24_000)
    const cached = prompt - between(200, 1200)
    return { prompt, cached: cached - (cached % 128), write: 0, output }
  }
  return { prompt: small ? between(300, 3000) : between(400, 9000), cached: 0, write: 0, output }
}

// demoCost 同服务端算费用：单价是每百万 token 的微美元，没有单独的缓存单价时按输入价；输入超过长上下文阈值时整次
// 按长上下文价；联网搜索按次另算。
function demoCost(q: DemoQuote, t: { prompt: number; cached: number; write: number; output: number; searches: number }): UsageCost {
  const long = q.rates.long && t.prompt > q.rates.long.threshold ? q.rates.long : undefined
  const r = long ?? q.rates
  const { read, write, writeLong } = cacheRates(r)
  const web = t.searches > 0 ? webSearchPrice() : 0
  const nanos = Math.round(((t.prompt - t.cached - t.write) * r.input + t.cached * read + t.write * write + t.output * r.output) / 1000) + t.searches * web * 1000
  return {
    nanos, model: q.model, source: q.source, input: r.input, cache_read: read, cache_write: write, cache_write_long: writeLong, output: r.output,
    ...(long ? { long: true } : {}), ...(q.band !== 'standard' ? { band: q.band } : {}), ...(web ? { web_search: web } : {}),
  }
}


let usage: UsageRecord[] = []
let nextUsageId = 1
// genUsage 编造近 3 天的用量：白天多、夜里少；大部分一次成功，少数换号后成功、无可用账号、请求错误或上游出错。
function genUsage() {
  const list: UsageRecord[] = []
  for (let t = start - 3 * DAY; t < start - MIN; ) {
    const hour = new Date(t).getHours()
    const busy = hour >= 9 && hour <= 23 ? 1 : 0.25
    t += Math.round((3 + rand() * 10) * MIN / busy)
    if (t >= start) break
    list.push(fakeRecord(t))
  }
  usage = list
}
function fakeRecord(at: number): UsageRecord {
  const client = weighted((Object.keys(clients) as ClientKind[]).map((k) => [k, clients[k].weight]))
  const { ip, ua } = clients[client]
  const m = weighted(clients[client].models)
  // 团队共享的 Key 只允许 Luna 模型；临时测试的 Key 两天前到期
  const keyId = m === demoModels.large ? 1 : at < start - 2 * DAY ? weighted([[1, 5], [2, 3], [3, 2]]) : weighted([[1, 6], [2, 4]])
  const stream = client === 'claude_code' || client === 'codex' || rand() < 0.5
  // 能接请求的账号：当时已经导入、没停用的
  const ready = accounts.filter((a) => a.id <= 4 && a.created_at < at)
  const first = ready[between(0, ready.length - 1)]
  const outcome = weighted<'ok' | 'retry' | 'no_account' | 'client_error' | 'capacity' | 'server_error' | 'canceled' | 'proxy'>([
    ['ok', 86], ['retry', 6], ['no_account', 2], ['client_error', 2], ['capacity', 1], ['server_error', 1], ['canceled', 1], ['proxy', 1],
  ])
  const tokens = demoTokens(client, m)
  // 耗时：上游开始响应（首字）、出第一个输出，再按每秒 45～110 token 输出；约 5% 上游很慢（开始响应 2.4～7.2 秒）。
  // 上游连接多数复用，约七分之一新建（经代理握手 250～550 毫秒）。都从同一个随机值推出，不多抽随机数，其余演示数据不变
  const base = between(600, 1800)
  const header = base % 20 === 0 ? base * 4 : base
  const connReused = base % 7 !== 0
  const connMs = connReused ? 0 : 250 + (base % 300)
  const firstText = header + between(300, 2500)
  const total = firstText + Math.round((tokens.output / between(45, 110)) * 1000)
  const attempts: UsageAttempt[] = []
  const att = (a: DemoAccount, status: number, result: string, extra: Partial<UsageAttempt> = {}): UsageAttempt => ({
    try: attempts.length + 1, account_id: a.id, account: a.email, model: m.id, status, result, duration_ms: between(300, 1800), ...extra,
  })
  let status = 200
  let error: { kind: string; reason?: string; message?: string; raw?: string } | undefined
  let request: UsageRequestSummary | undefined
  let requestBody: 'saved' | undefined
  const upstream = (e: (typeof upstreamErrors)[keyof typeof upstreamErrors]) => ({
    kind: e.kind, ...(e.reason ? { reason: e.reason } : {}), message: e.message, raw: rawOf(e),
  })
  if (outcome === 'ok') attempts.push(att(first, 200, 'success', { duration_ms: total }))
  else if (outcome === 'retry') {
    const second = ready.find((a) => a.id !== first.id) ?? first
    attempts.push(att(first, 429, 'rate_limit', { error: upstreamErrors.rateLimit.message, cooldown_ms: 60_000 }))
    attempts.push(att(second, 200, 'success', { duration_ms: total }))
  } else if (outcome === 'no_account') {
    status = 429
    error = { kind: 'no_account', message: 'all accounts are cooling down for this model' }
  } else if (outcome === 'canceled') {
    status = 499
    attempts.push(att(first, 0, 'canceled', { error: 'context canceled' }))
    error = { kind: 'canceled', message: '客户端在拿到结果前断开' }
  } else if (outcome === 'proxy') {
    status = 503
    attempts.push(att(first, 0, 'proxy', { error: 'proxyconnect tcp: dial tcp 192.0.2.30:1080: connect: connection refused' }))
    error = { kind: 'proxy', message: 'proxyconnect tcp: dial tcp 192.0.2.30:1080: connect: connection refused' }
  } else if (outcome === 'client_error') {
    status = 400
    attempts.push(att(first, 400, 'client_error', { error: upstreamErrors.badRequest.message }))
    error = upstream(upstreamErrors.badRequest)
    request = demoRequestSummary(client, m)
    requestBody = 'saved' // 演示：这些失败请求的正文"已保存"，详情里可以下载示例
  } else if (outcome === 'capacity') {
    // 容量不足和账号无关，不换号
    status = 429
    attempts.push(att(first, 429, 'model_capacity', { error: upstreamErrors.capacity.message }))
    error = upstream(upstreamErrors.capacity)
  } else {
    status = 503
    for (const a of ready.slice(0, 3)) attempts.push(att(a, 500, 'server_error', { error: upstreamErrors.server.message, cooldown_ms: 30_000 }))
    error = { ...upstream(upstreamErrors.server), message: 'upstream is temporarily unavailable, retry later' }
    request = demoRequestSummary(client, m)
  }
  const ok = status === 200
  const last = attempts.at(-1)
  // 服务档位：Codex 偶尔开 Fast（请求写 priority）；联网搜索：Codex 偶尔搜几次
  const serviceTier = client === 'codex' && rand() < 0.15 ? 'priority' : ''
  const searches = ok && client === 'codex' && rand() < 0.1 ? between(1, 3) : 0
  const price = ok ? priceOf(m.id, serviceTier) : null
  const cost = price ? demoCost(price, { ...tokens, searches }) : undefined
  // 会话粘性的依据：Claude Code 带会话头（部分是子代理），Codex 在 prompt_cache_key 里带会话 ID（部分是子代理，跟着主对话），SDK 部分带 X-Session-Id
  // 或 prompt_cache_key；其余没有会话标识，按对话开头的内容粘（不算对话，上游不走 WebSocket）
  const sessionSource = client === 'claude_code' ? (rand() < 0.2 ? 'claude_code_agent' as const : 'claude_code' as const)
    : client === 'codex' ? (rand() < 0.15 ? 'codex_subagent' as const : 'prompt_cache_key' as const)
    : client === 'sdk' && rand() < 0.4 ? 'header' as const : client === 'openai' && rand() < 0.5 ? 'prompt_cache_key' as const : undefined
  const affinitySource = sessionSource ?? ('content' as const)
  const reasoning = client === 'claude_code' ? (m === demoModels.small ? '' : m === demoModels.large ? 'high' : 'medium')
    : client === 'codex' ? weighted([['medium', 6], ['high', 4], ['xhigh', 1], ['max', 1], ['disabled', 1]]) // disabled 是 persistent 档位
    : client === 'sdk' && m !== demoModels.small ? weighted([['', 2], ['adaptive', 2], ['budget:4096', 1]])
    : client === 'openai' && m !== demoModels.small ? weighted([['', 3], ['medium', 1], ['high', 1]]) : ''
  // 连接方式：Codex 多数经 WebSocket 连进来；认得出对话的请求上游多走 WebSocket，多数复用连接，Codex 的历史带条目 ID，
  // 复用时多数只发新增内容；其余走 HTTP/2
  const upWS = !!sessionSource && rand() < 0.9
  const reused = upWS && rand() < 0.8
  const transport = {
    client: client === 'codex' && rand() < 0.7 ? 'websocket' : 'http',
    upstream: last?.status ? (upWS ? 'websocket' : 'HTTP/2.0') : undefined,
    reused: reused || undefined,
    incremental: (reused && client === 'codex' && rand() < 0.85) || undefined,
  }
  const limit = (a: DemoAccount | undefined) => (a ? a.max_concurrency || defaultLimit(a) : 0)
  const okAccount = ok && last ? accounts.find((a) => a.id === last.account_id) : undefined
  // Codex 偶尔经生图工具生图、改图
  if (client === 'codex' && okAccount && base % 17 === 0) return imageRecord(at, keyId, okAccount, ip, ua, base, limit(okAccount))
  // 结束原因：大多完整返回；少数到了输出上限被截断，偶尔被内容过滤
  const incomplete = !ok ? '' : weighted<string>([['', 95], ['max_output_tokens', 4], ['content_filter', 1]])
  // 降智：偶尔上游把请求换成别的模型；Codex 换号后回放的推理偶尔被上游删掉
  const served = ok && rand() < 0.01 ? 'gpt-5.2' : ''
  const removed = ok && client === 'codex' && rand() < 0.03 ? { model_mismatch: between(1, 3) } : undefined
  // 删了推理的请求也记结构摘要
  if (removed) request = demoCodexSummary(m, !!transport.incremental)
  return {
    id: nextUsageId++, request_id: hex(16), api_key_id: keyId, account_id: okAccount?.id ?? 0,
    protocol: client === 'openai' ? 'openai' : client === 'codex' ? 'openai_responses' : 'anthropic', request_model: client === 'claude_code' || client === 'sdk' || client === 'curl' ? m.alias : m.id,
    resolved_model: m.id, upstream_model: served, reasoning, service_tier: serviceTier,
    prompt_tokens: ok ? tokens.prompt : 0, output_tokens: ok ? tokens.output : 0,
    cached_tokens: ok ? tokens.cached : null, cache_write_tokens: ok ? tokens.write : null, cache_write_long_tokens: ok ? 0 : null,
    thoughts_tokens: null, web_search_calls: searches, image_tokens: 0,
    total_tokens: ok ? tokens.prompt + tokens.output : 0, credits: !!okAccount && demoOnCredits(okAccount, at),
    status_code: status, stream, first_token_ms: ok ? header : null, latency_ms: ok ? total : between(40, 3000),
    created_at: at, client_ip: ip, user_agent: ua,
    detail: {
      timings: ok ? { acquire_ms: 0, conn_reused: connReused, conn_ms: connMs, sent_ms: connMs + 2 + (base % 5), header_ms: header, first_text_ms: firstText, ...(stream ? { max_gap_ms: Math.max(30, Math.min(total - firstText, between(150, 3500))) } : {}) } : undefined,
      slot: okAccount ? { in_use: between(1, limit(okAccount)), limit: limit(okAccount) } : undefined,
      attempts: attempts.length ? attempts : undefined,
      error,
      response_id: last && last.status ? uuid() : undefined,
      request,
      request_body: requestBody,
      affinity: ok && affinitySource ? { result: weighted<'hit' | 'new' | 'diverted' | 'switched'>([['hit', 70], ['new', 22], ['diverted', 5], ['switched', 3]]), source: affinitySource } : undefined,
      cost,
      stop_reason: ok ? (incomplete ? 'incomplete' : 'completed') : undefined,
      upstream_stop_reason: incomplete || undefined,
      reasoning_removed: removed,
      transport,
    },
    cost_nanos: cost?.nanos ?? null,
  }
}
// imageRecord 是一次 Codex 生图（gpt-image-2，非流式，几十秒）的用量：输入是提示词，改图时另有图片，输出全是图片。
// 从 fakeRecord 已经抽过的随机值推出，不多抽随机数，其余演示数据不变。
function imageRecord(at: number, keyId: number, account: DemoAccount, ip: string, ua: string, base: number, limit: number): UsageRecord {
  const model = 'gpt-image-2'
  const image = base % 3 === 0 ? 1200 + (base % 500) : 0
  const prompt = 30 + (base % 150) + image
  const output = [1056, 1584, 4160][base % 3]
  const total = 28_000 + (base % 40) * 1000
  const q = priceOf(model, '')
  const img = prices.models.find((r) => r.model === model)?.official?.price.image
  const cost: UsageCost | undefined = q && img
    ? {
        nanos: Math.round(((prompt - image) * q.rates.input + image * img.input + output * img.output) / 1000),
        model: q.model, source: q.source, input: q.rates.input, cache_read: cacheRates(q.rates).read, output: img.output,
        image_input: img.input, image_cache_read: img.cache_read ?? img.input,
      }
    : undefined
  return {
    id: nextUsageId++, request_id: hex(16), api_key_id: keyId, account_id: account.id, protocol: 'openai_images',
    request_model: model, resolved_model: model, upstream_model: '', reasoning: '', service_tier: '',
    prompt_tokens: prompt, output_tokens: output, cached_tokens: 0, cache_write_tokens: null, cache_write_long_tokens: null,
    thoughts_tokens: null, web_search_calls: 0, image_tokens: image, total_tokens: prompt + output, credits: false,
    status_code: 200, stream: false, first_token_ms: total - 40, latency_ms: total, created_at: at, client_ip: ip, user_agent: ua,
    detail: {
      timings: { acquire_ms: 0, conn_reused: true, conn_ms: 0, sent_ms: 3, header_ms: total - 40 },
      slot: { in_use: 1 + (base % Math.max(1, limit)), limit },
      attempts: [{ try: 1, account_id: account.id, account: account.email, model, status: 200, result: 'success', duration_ms: total }],
      response_id: uuid(),
      affinity: { result: 'hit', source: 'codex_turn' },
      cost,
      transport: { client: 'http', upstream: 'HTTP/1.1' },
      // Codex 生图不写尺寸、质量，上游自己选；改图带一张原图
      image: {
        op: image ? 'edit' : 'generation', prompt_chars: 20 + (base % 160), ...(image ? { inputs: 1 } : {}),
        returned: 1, bytes: 1_100_000 + (base % 90) * 10_000,
        served_size: ['1024x1024', '1024x1536', '1536x1024'][base % 3], served_quality: 'high', served_background: 'opaque',
      },
    },
    cost_nanos: cost?.nanos ?? null,
  }
}
// demoRequestSummary 是演示用的失败请求结构摘要（不含文字）。
function demoRequestSummary(client: ClientKind, m: DemoModel): UsageRequestSummary {
  const messages = (client === 'claude_code' ? between(4, 40) : between(1, 5)) * 2 - 1
  const claudeCode = client === 'claude_code'
  const calls = claudeCode ? (messages - 1) / 2 : 0
  return {
    bytes: between(8, claudeCode ? 600 : 60) * 1024, turns: messages + calls * 2,
    items: { message: messages, ...(calls ? { function_call: calls, function_call_output: calls } : {}) },
    roles: { user: (messages + 1) / 2, assistant: (messages - 1) / 2 },
    text_chars: between(400, claudeCode ? 400_000 : 20_000), system_chars: claudeCode ? between(12_000, 30_000) : rand() < 0.5 ? between(200, 2000) : 0,
    media: rand() < 0.2 ? [{ mime_type: 'image/png', count: between(1, 3), bytes: between(80, 900) * 1024 }] : undefined,
    function_calls: calls || undefined,
    function_responses: calls || undefined,
    tools: claudeCode ? between(15, 30) : undefined,
    other_tools: claudeCode && rand() < 0.3 ? ['web_search'] : undefined,
    generation: { max_output_tokens: claudeCode ? 32_000 : 4096, ...(m === demoModels.small ? {} : { effort: m === demoModels.large ? 'high' : 'medium' }) },
  }
}
// demoCodexSummary 是演示用的 Codex 请求结构摘要（删了推理的请求记）：多轮工具调用，每步带推理；增量续接时只发了新增的工具结果。
function demoCodexSummary(m: DemoModel, incremental: boolean): UsageRequestSummary {
  const steps = between(10, 120)
  const messages = between(3, 12)
  const sent = between(1, 3)
  const bytes = incremental ? sent * between(1, 8) * 1024 : between(200, 1200) * 1024
  return {
    bytes, turns: messages + steps * 3,
    items: { message: messages, reasoning: steps, function_call: steps, function_call_output: steps },
    roles: { developer: 1, user: messages - 2, assistant: 1 },
    text_chars: between(80_000, 600_000), system_chars: between(8000, 20_000),
    function_calls: steps, function_responses: steps, tools: between(8, 20), other_tools: ['web_search'],
    generation: { effort: m === demoModels.large ? 'high' : 'medium', summary: 'auto' },
    ...(incremental ? { sent: { bytes, turns: sent, items: { function_call_output: sent }, text_chars: between(200, 8000), system_chars: 0, function_responses: sent } } : {}),
  }
}

// --- 设置 ---

// 套餐和默认并发上限，同服务端的 Codex 适配（internal/codex/catalog.go 的 codexPlans）。
const plan = (id: string, name: string, group: string, codes: string[], concurrency: number): PlanInfo => ({ id, name, group, codes, concurrency, accounts: 0 })
const demoPlans: PlanInfo[] = [
  plan('free', 'Free', '个人', ['free'], 1),
  plan('go', 'Go', '个人', ['go'], 1),
  plan('plus', 'Plus', '个人', ['plus'], 2),
  plan('pro100', 'Pro 100', '个人', ['prolite'], 5),
  plan('pro200', 'Pro 200', '个人', ['pro'], 10),
  plan('pro500', 'Pro 500', '个人', ['promax'], 20),
  plan('business', 'Business', '团队和企业', ['team', 'self_serve_business_usage_based'], 2),
  plan('business_premium', 'Business Premium', '团队和企业', ['self_serve_business_prolite'], 5),
  plan('enterprise', 'Enterprise', '团队和企业', ['enterprise', 'hc', 'business', 'ent26', 'hc_consumption', 'law', 'finserv', 'enterprise_cbp_usage_based'], 10),
  plan('enterprise_automation', 'Enterprise (Automation)', '团队和企业', ['enterprise_cbp_automation'], 10),
  plan('edu', 'Edu', '教育和科研', ['edu', 'education'], 2),
  plan('edu_plus', 'Edu Plus', '教育和科研', ['edu_plus'], 2),
  plan('edu_pro', 'Edu Pro', '教育和科研', ['edu_pro'], 5),
  plan('academic', 'Academic Researchers', '教育和科研', ['sci'], 2),
  plan('academic_plus', 'Academic Researchers Plus', '教育和科研', ['sci_plus'], 5),
]

const schedulingDefaults: Scheduling = {
  concurrency_plans: {}, concurrency: 5, slot_wait: 30,
  max_attempts: 3, cooldown_wait: 30, rate_limit_base: 60, rate_limit_max: 300, server_error_cooldown: 30,
  quota_refresh: 900, low_quota: 10, stream_idle: 300,
  require_proxy: false, strategy: 'round_robin', reset_window: 'long', reset_tolerance_minutes: 0, sticky: true, sticky_mode: 'strict', sticky_ttl: 3600,
  tos_pause: false, tos_pause_hours: 6, upstream_websocket: true, upstream_websocket_wait_ms: 2000, upstream_websocket_idle: 16,
  key_queue: 10, key_queue_wait: 30,
  window_open_enabled: false, window_open_cron: [], window_open_model: '', window_open_timezone: '',
  timezone_rewrite: true, timezone_default: '', strip_workspace_git: false,
  reset_credit_auto: false, reset_credit_max_remaining: 0, reset_credit_lead_minutes: 60,
  reroute_cooldown_hours: 24, connect_retries: 1, repair_reasoning: true,
}
let scheduling: Scheduling = { ...schedulingDefaults }
// 按套餐的默认并发上限（套餐的默认值叠上改过的），和服务端一样没列到的套餐用其他套餐的。
const concurrencyDefaults = (): Concurrency => ({
  plans: Object.fromEntries(demoPlans.map((p) => [p.id, scheduling.concurrency_plans[p.id] ?? p.concurrency])),
  other: scheduling.concurrency,
})
const defaultLimit = (a: DemoAccount) => concurrencyDefaults().plans[a.tier] ?? scheduling.concurrency
let retention: RetentionSettings = { enabled: true, days: 90 }
// 告警通知：演示站不真的发送，发送测试直接算成功。
const notifyDefaults: NotifySettings = {
  events: {
    account_banned: true, token_invalid: true, no_account: true, pool_pause: true, proxy_failed: false, new_version: false,
    disk_low: true, quota_account: false, quota_pool: true, plan_expiring: true, plan_expired: true, reset_credit: true, model_reroute: true,
  },
  instance: '',
  timezone: '',
  quota_levels: [80, 95],
  plan_expiring_days: 3,
}
let notifySettings: NotifySettings = { ...notifyDefaults, events: { ...notifyDefaults.events } }
const notifyChannels: NotifyChannel[] = [
  { id: 1, name: '运维群', type: 'dingtalk', enabled: true, hint: 'oapi.dingtalk.com/…9f3c', has_secret: true, last_sent_at: start - 3 * HOUR, last_error: '', created_at: start - 5 * DAY },
]
let lastPurge: RetentionView['last'] = { at: start - 20 * HOUR, days: 90, deleted: 0, duration_ms: 12, manual: false }

// 用量要用到上面的并发设置（记录里的并发占用），放在设置之后生成。
genUsage()
for (const k of keys) k.last_used_at = Math.max(0, ...usage.filter((r) => r.api_key_id === k.id).map((r) => r.created_at))

// --- 视图 ---

const proxyById = (id: number) => proxies.find((p) => p.id === id)
// demoClass 同服务端 classifyAccount：停用 → 暂停 → 冷却 → 预热 → 可用，账号页的 state 和概览的号池状态都按它算。
type DemoClass = 'disabled' | 'unsynced' | 'paused' | 'cooling' | 'warming' | 'available'
function demoClass(a: DemoAccount, now: number): DemoClass {
  if (a.status !== 'enabled') return 'disabled'
  if (a.proxy_paused_until > now || proxyById(a.proxy_id)?.status === 'disabled' || (scheduling.require_proxy && !a.proxy_id)) return 'paused'
  if (a.cooldowns.some((c) => c.until > now) || demoCapped(a, now).length || (planExhausted(a.quota, now) && !demoOnCredits(a, now))) return 'cooling'
  return demoWarmup(a, now) ? 'warming' : 'available'
}
// demoCapped 同服务端 quotaCapped：已用到调度上限、还没到重置时间的窗口名。
function demoCapped(a: DemoAccount, now: number): string[] {
  return (a.quota ?? [])
    .filter((w) => {
      const limit = a.quota_settings[w.name]?.limit ?? 0
      return limit > 0 && !(w.reset_at && now >= w.reset_at) && (1 - w.remaining) * 100 >= limit - 1e-6
    })
    .map((w) => w.name)
}
// demoOnCredits 同服务端：套餐额度用完了、开了点数续用、点数能用，扣点数接着用。
function demoOnCredits(a: DemoAccount, now: number): boolean {
  return !!planExhausted(a.quota, now) && a.use_credits && !!a.credits?.usable
}
const demoStates: Record<DemoClass, AccountState> = { disabled: 'pending', unsynced: 'pending', paused: 'paused', cooling: 'cooling', warming: 'ok', available: 'ok' }

function accountView(a: DemoAccount): Account {
  const p = proxyById(a.proxy_id)
  const now = Date.now()
  const cooldowns: Cooldown[] = a.cooldowns.filter((c) => c.until > now)
  const { proxy_id: _, ...rest } = a
  return {
    ...rest, cooldowns, model_count: a.models.length, in_flight: live.in_flight[String(a.id)] ?? 0, warmup: demoWarmup(a, now),
    state: demoStates[demoClass(a, now)], quota_capped: demoCapped(a, now), on_credits: demoOnCredits(a, now),
    proxy: p
      ? {
          id: p.id,
          name: p.name,
          egress_ip: p.egress_ip,
          egress_country: p.egress_country,
          egress_region: p.egress_region,
          egress_city: p.egress_city,
          check_error: p.check_error,
          status: p.status,
        }
      : null,
  }
}
function proxyView(p: DemoProxy): Proxy {
  return { ...p, accounts: accounts.filter((a) => a.proxy_id === p.id).map((a) => ({ id: a.id, email: a.email })) }
}
const proxyList = () => ({ proxies: proxies.map(proxyView) })

// 每天、每月按本地时区划分（服务器时区）。
function periodStart(period: string, now: number): number {
  const d = new Date(now)
  if (period === 'day') return new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  if (period === 'month') return new Date(d.getFullYear(), d.getMonth(), 1).getTime()
  return 0
}
function periodReset(period: string, now: number): number {
  const d = new Date(now)
  if (period === 'day') return new Date(d.getFullYear(), d.getMonth(), d.getDate() + 1).getTime()
  if (period === 'month') return new Date(d.getFullYear(), d.getMonth() + 1, 1).getTime()
  return 0
}
function sumCost(list: UsageRecord[]): number | null {
  const priced = list.filter((r) => r.cost_nanos !== null)
  return priced.length ? priced.reduce((s, r) => s + (r.cost_nanos ?? 0), 0) : null
}
function keyView(k: DemoKey): ApiKey {
  const now = Date.now()
  const mine = usage.filter((r) => r.api_key_id === k.id)
  const recent = mine.filter((r) => r.created_at >= now - 30 * DAY)
  const since = periodStart(k.token_period, now)
  return {
    ...k, expired: k.expires_at > 0 && k.expires_at <= now,
    period_used: k.token_limit > 0 ? mine.filter((r) => r.created_at >= since).reduce((s, r) => s + r.total_tokens, 0) : 0,
    period_reset_at: k.token_limit > 0 ? periodReset(k.token_period, now) : 0,
    recent: { requests: recent.length, tokens: recent.reduce((s, r) => s + r.total_tokens, 0), cost_nanos: sumCost(recent) },
  }
}
// 失败分类的来源，同服务端 relay.failureSources（以服务端为准）。
const gatewayKinds = ['key_quota', 'key_concurrency', 'key_rate', 'model_not_allowed', 'invalid_request', 'request_too_large', 'input_too_large', 'pool_paused', 'model_not_found', 'no_account', 'stream_idle']
function failureSource(r: UsageRecord): FailureSource | undefined {
  const kind = r.status_code >= 200 && r.status_code < 300 ? '' : r.detail?.error?.kind
  if (!kind) return undefined
  if (gatewayKinds.includes(kind)) return 'gateway'
  if (kind === 'transport' || kind === 'proxy') return 'network'
  if (kind === 'canceled') return 'client'
  return 'upstream'
}

function logView(r: UsageRecord): UsageLog {
  const a = accounts.find((x) => x.id === r.account_id)
  const k = keys.find((x) => x.id === r.api_key_id)
  return { ...r, account_email: a?.email ?? '', api_key_name: k?.name ?? '', api_key_prefix: k?.prefix ?? '', source: failureSource(r) }
}

// 新号预热与请求节奏的设置（接口在下面"设置"一节）。放在这里是因为加载时 tickLive 就要用。
let metering: Metering = { downstream_rate: 0 }
let warmup: Warmup = { enabled: false, initial_concurrency: 1, successes: 20, age_minutes: 120, initial_interval_ms: 1500, min_interval_ms: 0 }

// demoWarmup 按演示站的预热设置和账号导入时间模拟预热情况（成功数按导入后每 5 分钟一次估），
// 算法同号池：进度取号龄和成功数的较大者，并发上限、请求间隔随进度线性变化。预热关闭或已预热完时没有。
function demoWarmup(a: DemoAccount, now: number): WarmupState | undefined {
  if (!warmup.enabled || a.status !== 'enabled' || (warmup.age_minutes <= 0 && warmup.successes <= 0)) return undefined
  const ageMin = Math.max(0, (now - a.created_at) / MIN)
  const successes = Math.min(warmup.successes, Math.floor(ageMin / 5))
  let progress = warmup.age_minutes > 0 ? Math.min(ageMin / warmup.age_minutes, 1) : 0
  if (warmup.successes > 0) progress = Math.max(progress, Math.min(successes / warmup.successes, 1))
  if (progress >= 1) return undefined
  const normal = a.max_concurrency || defaultLimit(a)
  const initial = Math.max(warmup.initial_concurrency, 1)
  const limit = initial >= normal ? normal : Math.min(normal, initial + Math.round((normal - initial) * progress))
  const interval = Math.round(warmup.initial_interval_ms + (warmup.min_interval_ms - warmup.initial_interval_ms) * progress)
  return {
    progress, successes, success_target: warmup.successes, age_minutes: Math.floor(ageMin), age_target: warmup.age_minutes,
    limit, normal, interval_ms: Math.max(0, interval),
  }
}

// 实时并发：每次读取时在 0～2 之间轻微变化，看起来像有流量在跑；预热中的账号带上预热情况。
const live: Live = { in_flight: {}, total: 0, warmup: {}, pool_pause: null, now: start }
function tickLive(): Live {
  const now = Date.now()
  live.in_flight = {}
  live.warmup = {}
  for (const a of accounts) {
    if (a.status !== 'enabled') continue
    // 预热情况和号池一样不看代理：代理停用只是暂停调度，预热进度照算
    const w = demoWarmup(a, now)
    if (w) live.warmup[String(a.id)] = w
    if (proxyById(a.proxy_id)?.status === 'disabled') continue
    const n = Math.max(0, Math.round(Math.sin(now / 9000 + a.id * 1.7) * 1.4))
    if (n) live.in_flight[String(a.id)] = n
  }
  live.total = Object.values(live.in_flight).reduce((s, n) => s + n, 0)
  live.now = now
  return { ...live, in_flight: { ...live.in_flight }, warmup: { ...live.warmup } }
}
tickLive()

// 概览：同服务端，从 since（管理端传本地今天零点）起统计，不传时按近 24 小时（当前整点往前 23 小时）；
// 趋势固定从起点起 24 个小时，请求健康 96 格，按模型、按账号统计和趋势用同一个起点；昨日是昨天同一时段。
// 总计假装已经按保留期清理过一批更早的记录（演示总含已清理的部分）。
const demoArchived: UsageSummary = {
  requests: 18_420, successes: 18_105, prompt_tokens: 412_000_000, output_tokens: 9_800_000, cached_tokens: 236_000_000,
  total_tokens: 428_000_000, cost_nanos: 612_400_000_000, unpriced: 0,
}
// callerKinds 同服务端 relay.CallerFailure：调用方自己造成的失败，不算进可用率；localKinds 是网关和网络的失败。
const callerKinds = new Set(['client_error', 'invalid_request', 'request_too_large', 'input_too_large', 'canceled', 'key_quota', 'key_concurrency', 'key_rate', 'model_not_allowed', 'model_not_found'])
const localKinds = new Set(['no_account', 'pool_paused', 'stream_idle', 'transport', 'proxy'])
// clientRequest 报告是不是客户端（真实 Key）的请求：账号检测、降智检测记在不大于 0 的保留 Key 下，概览不算。
const clientRequest = (r: UsageRecord) => r.api_key_id > 0
// demoTotals 是全部用量的累计：内存里的记录加上假装已清理掉的那批。
function demoTotals(): UsageTotals {
  const totals = summarize(usage.filter(clientRequest))
  for (const k of Object.keys(demoArchived) as (keyof UsageSummary)[]) totals[k] += demoArchived[k]
  return { ...totals, since: start - 64 * DAY }
}
function summarize(rs: typeof usage): UsageSummary {
  const u: UsageSummary = { requests: 0, successes: 0, prompt_tokens: 0, output_tokens: 0, cached_tokens: 0, total_tokens: 0, cost_nanos: 0, unpriced: 0 }
  for (const r of rs) {
    u.requests++
    if (r.status_code >= 200 && r.status_code < 300) u.successes++
    u.prompt_tokens += r.prompt_tokens
    u.output_tokens += r.output_tokens
    u.cached_tokens += r.cached_tokens ?? 0
    u.total_tokens += r.total_tokens
    if (r.cost_nanos !== null) u.cost_nanos += r.cost_nanos
    else if (r.total_tokens > 0) u.unpriced++
  }
  return u
}
// percentile 同服务端：最近秩法，没有样本时为 undefined。
function percentile(vals: number[], p: number): number | undefined {
  if (!vals.length) return undefined
  const sorted = [...vals].sort((a, b) => a - b)
  return sorted[Math.max(Math.ceil((p * sorted.length) / 100), 1) - 1]
}
// average 是平均值（四舍五入到整数），没有样本时为 undefined，同服务端的平均首字。
function average(vals: number[]): number | undefined {
  return vals.length ? Math.round(vals.reduce((a, b) => a + b, 0) / vals.length) : undefined
}

// rateSample 是一条记录计入平均速率的 Token 和生成用时（毫秒），同服务端（store.RateMinTokens）：成功、不是生图、
// 输出加推理不少于 20 个 Token；生成用时 = 总耗时 − 首字。不计入时为 null。
function rateSample(r: UsageRecord): [number, number] | null {
  if (r.status_code < 200 || r.status_code >= 300 || r.protocol === 'openai_images') return null
  const tokens = r.output_tokens + (r.thoughts_tokens ?? 0)
  if (tokens < 20) return null
  const ms = r.first_token_ms !== null && r.latency_ms > r.first_token_ms ? r.latency_ms - r.first_token_ms : r.latency_ms
  return ms > 0 ? [tokens, ms] : null
}
// rateAvg 是一组记录的平均速率（Token/秒，按 Token 加权，保留一位小数），没有样本时为 undefined。
function rateAvg(rs: UsageRecord[]): number | undefined {
  let tokens = 0
  let ms = 0
  for (const r of rs) {
    const v = rateSample(r)
    if (v) {
      tokens += v[0]
      ms += v[1]
    }
  }
  return ms > 0 ? Math.round((tokens * 10000) / ms) / 10 : undefined
}
// firstTokenAvg 是一组记录里成功请求的平均首字。
function firstTokenAvg(rs: UsageRecord[]): number | undefined {
  return average(rs.filter((r) => r.status_code >= 200 && r.status_code < 300 && r.first_token_ms !== null).map((r) => r.first_token_ms as number))
}

function overview(since: number): Overview {
  const now = Date.now()
  const first = since || Math.floor(now / HOUR) * HOUR - 23 * HOUR
  const day = usage.filter((r) => r.created_at >= first && clientRequest(r))
  const byModel = new Map<string, ModelStat>()
  for (const r of day) {
    const s = byModel.get(r.request_model) ?? { model: r.request_model, requests: 0, prompt_tokens: 0, output_tokens: 0, total_tokens: 0, cost_nanos: null }
    s.requests++
    s.prompt_tokens += r.prompt_tokens
    s.output_tokens += r.output_tokens
    s.total_tokens += r.total_tokens
    if (r.cost_nanos !== null) s.cost_nanos = (s.cost_nanos ?? 0) + r.cost_nanos
    byModel.set(r.request_model, s)
  }
  for (const s of byModel.values()) {
    const rs = day.filter((r) => r.request_model === s.model)
    s.first_token_avg = firstTokenAvg(rs)
    s.rate_avg = rateAvg(rs)
  }
  const hourly: HourlyUsage[] = Array.from({ length: 24 }, (_, i) => ({
    start: first + i * HOUR, requests: 0, errors: 0, prompt_tokens: 0, output_tokens: 0, cached_tokens: 0, thoughts_tokens: 0, total_tokens: 0, cost_nanos: 0,
  }))
  const firstTok: number[][] = hourly.map(() => [])
  const latency: number[][] = hourly.map(() => [])
  for (const r of day) {
    const i = Math.floor((r.created_at - first) / HOUR)
    if (i < 0 || i >= 24) continue
    const h = hourly[i]
    h.requests++
    const ok = r.status_code >= 200 && r.status_code < 300
    if (!ok) h.errors++
    h.prompt_tokens += r.prompt_tokens
    h.output_tokens += r.output_tokens
    h.cached_tokens += r.cached_tokens ?? 0
    h.thoughts_tokens += r.thoughts_tokens ?? 0
    h.total_tokens += r.total_tokens
    h.cost_nanos += r.cost_nanos ?? 0
    if (ok) {
      latency[i].push(r.latency_ms)
      if (r.first_token_ms !== null) firstTok[i].push(r.first_token_ms)
    }
  }
  hourly.forEach((h, i) => {
    h.first_token_p50 = percentile(firstTok[i], 50)
    h.first_token_p95 = percentile(firstTok[i], 95)
    h.latency_p50 = percentile(latency[i], 50)
  })
  const health: HealthBucket[] = Array.from({ length: 96 }, (_, i) => ({ start: first + i * 15 * MIN, success: 0, upstream: 0, local: 0, caller: 0 }))
  const healthFirst: number[][] = health.map(() => [])
  for (const r of day) {
    const i = Math.floor((r.created_at - first) / (15 * MIN))
    const b = health[i]
    if (!b) continue
    const kind = r.detail?.error?.kind ?? ''
    if (r.status_code >= 200 && r.status_code < 300) {
      b.success++
      if (r.first_token_ms !== null) healthFirst[i].push(r.first_token_ms)
    } else if (callerKinds.has(kind)) b.caller++
    else if (localKinds.has(kind)) b.local++
    else b.upstream++
  }
  health.forEach((b, i) => {
    b.first_token_avg = average(healthFirst[i])
    b.rate_avg = rateAvg(day.filter((r) => Math.floor((r.created_at - first) / (15 * MIN)) === i))
  })
  const lv = tickLive()
  const byAccount = new Map<number, AccountUsage>()
  const accountFirst = new Map<number, number[]>()
  for (const r of day) {
    if (!r.account_id) continue
    const a = accounts.find((x) => x.id === r.account_id)
    const s = byAccount.get(r.account_id) ?? { account_id: r.account_id, name: a ? a.name || a.email || a.hint : '', email: a?.email ?? '', plan: a?.plan ?? '', tier: a?.tier ?? '', requests: 0, errors: 0, total_tokens: 0, last_at: 0, in_flight: lv.in_flight[String(r.account_id)] ?? 0 }
    s.requests++
    if (r.status_code < 200 || r.status_code >= 300) s.errors++
    s.total_tokens += r.total_tokens
    s.last_at = Math.max(s.last_at, r.created_at)
    if (r.status_code >= 200 && r.status_code < 300 && r.first_token_ms !== null) {
      accountFirst.set(r.account_id, [...(accountFirst.get(r.account_id) ?? []), r.first_token_ms])
    }
    byAccount.set(r.account_id, s)
  }
  for (const [id, s] of byAccount) {
    s.first_token_avg = average(accountFirst.get(id) ?? [])
    s.rate_avg = rateAvg(day.filter((r) => r.account_id === id))
  }
  const pool: PoolStatus = {
    total: accounts.length, available: 0, cooling: 0, warming: 0, paused: 0, disabled: 0, banned: 0, token_invalid: 0, unsynced: 0,
    slots: 0, in_flight: lv.total, limit_min: 0, limit_max: 0,
  }
  for (const a of accounts) {
    const c = demoClass(a, now)
    if (c === 'disabled') {
      pool.disabled++
      if (a.disabled_reason === REASON_SUSPENDED) pool.banned++
      if (a.disabled_reason === REASON_UNAUTHORIZED) pool.token_invalid++
      continue
    }
    if (c === 'unsynced' || c === 'paused') {
      pool[c]++
      continue
    }
    pool[c]++
    const w = demoWarmup(a, now)
    const limit = w ? w.limit : a.max_concurrency || defaultLimit(a)
    pool.slots += limit
    pool.limit_min = pool.limit_min ? Math.min(pool.limit_min, limit) : limit
    pool.limit_max = Math.max(pool.limit_max, limit)
  }
  return {
    today: summarize(day),
    yesterday: summarize(usage.filter((r) => r.created_at >= first - DAY && r.created_at < now - DAY && clientRequest(r))),
    totals: demoTotals(),
    hourly,
    health,
    first_token_avg: average(healthFirst.flat()),
    rate_avg: rateAvg(day),
    usage_by_model: [...byModel.values()].sort((a, b) => b.requests - a.requests),
    by_account: [...byAccount.values()].sort((a, b) => b.requests - a.requests),
    pool,
  }
}

function accountStats(id: number, since: number): AccountStats {
  const byModel = new Map<string, { attempts: number; success: number; ms: number }>()
  const errors: AccountStats['recent_errors'] = []
  for (const r of usage) {
    if (r.created_at < since) continue
    for (const a of r.detail?.attempts ?? []) {
      if (a.account_id !== id) continue
      const s = byModel.get(a.model) ?? { attempts: 0, success: 0, ms: 0 }
      s.attempts++
      if (a.result === 'success') {
        s.success++
        s.ms += a.duration_ms
      } else {
        errors.push({ usage_id: r.id, created_at: r.created_at, model: a.model, status: a.status ?? 0, result: a.result, error: a.error ?? '', cooldown_ms: a.cooldown_ms ?? 0 })
      }
      byModel.set(a.model, s)
    }
  }
  return {
    models: [...byModel.entries()].map(([model, s]) => ({ model, attempts: s.attempts, success: s.success, avg_ms: s.success ? Math.round(s.ms / s.success) : 0 })).sort((a, b) => b.attempts - a.attempts),
    recent_errors: errors.sort((a, b) => b.created_at - a.created_at).slice(0, 10),
    cost_nanos: sumCost(usage.filter((r) => r.account_id === id && r.created_at >= since)),
  }
}

function keyStats(id: number, since: number): { models: KeyModelStat[] } {
  const byModel = new Map<string, KeyModelStat & { ms: number }>()
  for (const r of usage) {
    if (r.api_key_id !== id || r.created_at < since) continue
    const s = byModel.get(r.request_model) ?? { model: r.request_model, requests: 0, success: 0, tokens: 0, avg_ms: 0, cost_nanos: null, ms: 0 }
    s.requests++
    if (r.status_code >= 200 && r.status_code < 300) {
      s.success++
      s.ms += r.latency_ms
    }
    s.tokens += r.total_tokens
    if (r.cost_nanos !== null) s.cost_nanos = (s.cost_nanos ?? 0) + r.cost_nanos
    byModel.set(r.request_model, s)
  }
  return {
    models: [...byModel.values()].map(({ ms, ...s }) => ({ ...s, avg_ms: s.success ? Math.round(ms / s.success) : 0 })).sort((a, b) => b.requests - a.requests),
  }
}

function retentionView(): RetentionView {
  const oldest = usage.reduce((m, r) => Math.min(m, r.created_at), Infinity)
  return {
    settings: { ...retention }, records: usage.length, oldest_at: Number.isFinite(oldest) ? oldest : 0, expired: 0,
    db_bytes: 1_800_000 + usage.length * 900, last: lastPurge, running: false,
  }
}

// --- 路由 ---

class DemoError extends Error {
  constructor(public status: number, message: string) {
    super(message)
  }
}
const fail = (status: number, message: string): never => {
  throw new DemoError(status, message)
}
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))
const ok = { ok: true }

function findAccount(id: number): DemoAccount {
  return accounts.find((a) => a.id === id) ?? fail(404, 'account not found')
}
function findKey(id: number): DemoKey {
  return keys.find((k) => k.id === id) ?? fail(404, 'key not found')
}
function findProxy(id: number): DemoProxy {
  return proxies.find((p) => p.id === id) ?? fail(404, 'proxy not found')
}

type Body = Record<string, unknown>
type Handler = (m: RegExpMatchArray, q: URLSearchParams, body: Body) => unknown
const routes: [string, RegExp, Handler][] = []
const on = (method: string, pattern: string, h: Handler) => routes.push([method, new RegExp(`^${pattern}$`), h])

on('GET', '/session', () => ({ version: import.meta.env.VITE_APP_VERSION || 'demo' }))

// 版本：演示站已是最新版本，不演示升级（升级会重启服务、刷新页面）。
const demoVersion = import.meta.env.VITE_APP_VERSION || 'demo'
const systemView = (): SystemView => ({
  version: demoVersion,
  deployment: 'docker',
  can_check: true,
  can_upgrade: true,
  latest: { version: demoVersion, notes: '', url: 'https://github.com/shiceai/codex2api/releases', published_at: start - DAY },
  update_available: false,
  checked_at: start,
  progress: {},
})
on('GET', '/system', systemView)
// 查新版本：演示站固定是最新版本。
on('POST', '/system/check', async () => {
  await sleep(between(300, 700))
  return systemView()
})

// 模型别名：演示站只存在内存里，试解析同服务端（先看目录，再去掉 [...] 和日期后缀，最后按规则通配）；
// 认不认识按目录里的模型 ID 判断。和服务端一样没有预置规则。
const aliasPresets: { pattern: string; target: string }[] = []
// 演示数据里 Claude Code 等 Anthropic 接口的客户端写 claude-* 的名字，这几条规则把它们对到 Codex 模型。
let aliasSettings = {
  use_presets: true,
  rules: `claude-sonnet-5-5 => ${demoModels.main.id}\nclaude-opus-5-5 => ${demoModels.large.id}\nclaude-haiku-5-5 => ${demoModels.small.id}`,
}
const aliasView = () => ({ settings: aliasSettings, presets: aliasPresets })
const escapeRegExp = (x: string) => x.replace(/[.+?^${}()|[\]\\]/g, (c) => '\\' + c)
// stripModelSuffix 同服务端 normalizeModelName：去掉首尾空白、转小写，再去掉末尾的 [...] 和 -YYYYMMDD 日期。
function stripModelSuffix(id: string): string {
  let n = id.trim().toLowerCase()
  for (let prev = ''; prev !== n; ) {
    prev = n
    n = n.replace(/(.)(\[[^\]]*\]|-\d{8})$/, '$1')
  }
  return n
}
// directId 是名字不走规则就能对上的目录模型：原名，或去掉后缀后。
const directId = (id: string) => catalogId(id) ?? catalogId(stripModelSuffix(id))
const knownModel = (id: string) => !!directId(id)
const aliasGlob = (p: string, x: string) => new RegExp('^' + p.split('*').map(escapeRegExp).join('.*') + '$').test(x)
// customAliases 是自定义规则：name 是规则里写的别名（保留大小写），pattern 是小写的模式。
const customAliases = () =>
  aliasSettings.rules
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l && !l.startsWith('#') && l.includes('=>'))
    .map((l) => {
      const name = l.split('=>')[0].trim()
      return { name, pattern: name.toLowerCase(), target: l.split('=>')[1].trim() }
    })
// 能列进模型列表的别名（简化版）：不带 *。目录本来就认的名字（如带日期的官方写法）不走规则，名字不是那个模型的 id 时
// 照它实际对应的模型列出；其余要第一条匹配的就是它、目标在目录里。
const listableAliases = () => {
  const rules = customAliases()
  const out: { id: string; target: string }[] = []
  // 同一个名字（不分大小写）只列一次，同服务端。
  const push = (id: string, target: string) => {
    if (!out.some((a) => a.id.toLowerCase() === id.toLowerCase())) out.push({ id, target })
  }
  for (const r of rules.filter((r) => !r.pattern.includes('*'))) {
    const id = directId(r.pattern)
    if (id) {
      if (r.pattern !== id.toLowerCase()) push(r.name, id)
    } else if (rules.find((x) => aliasGlob(x.pattern, r.pattern)) === r && knownModel(r.target)) {
      push(r.name, r.target)
    }
  }
  return out
}
// 对外模型列表的隐藏规则和列出别名的开关（演示站只存在内存里）；对外模型取模型目录。
let modelListSettings = { hidden: '', list_aliases: false }
// 模型列表预览：号池的模型，加上官方价格表里的图片模型（同 /v1/models 的 OpenAI 格式，号池里有付费账号）。
const modelListView = () => ({
  settings: modelListSettings,
  models: [
    ...catalog.models.map((m) => ({ id: m.id, name: m.name })),
    ...prices.models
      .filter((r) => r.official?.price.image && !catalog.models.some((m) => m.id === r.model))
      .map((r) => ({ id: r.model, name: r.official?.name || r.model })),
  ],
  aliases: listableAliases(),
})
on('GET', '/settings/model-list', modelListView)
on('PUT', '/settings/model-list', (_m, _q, b) => {
  const hidden = String(b.hidden ?? '')
  const bad = hidden.split('\n').findIndex((l) => !l.trim().startsWith('#') && /\S\s+\S/.test(l.trim()))
  if (bad >= 0) fail(400, `第 ${bad + 1} 行不能有空格：每行写一个模型名或通配规则`)
  modelListSettings = { hidden, list_aliases: b.list_aliases === true }
  return modelListView()
})
on('GET', '/settings/model-aliases', aliasView)
on('PUT', '/settings/model-aliases', (_m, _q, b) => {
  aliasSettings = { use_presets: b.use_presets !== false, rules: String(b.rules ?? '') }
  return aliasView()
})
on('POST', '/settings/model-aliases/test', (_m, _q, b) => {
  const model = String(b.model ?? '')
  const known = knownModel
  const glob = aliasGlob
  const custom = customAliases().map(({ pattern, target }) => ({ pattern, target }))
  const rules = [...custom, ...(aliasSettings.use_presets ? aliasPresets : [])]
  const normalized = stripModelSuffix(model)
  let target = catalogId(model) ? model : normalized
  let rule: { pattern: string; target: string } | null = null
  if (!known(target)) {
    rule = rules.find((r) => glob(r.pattern, normalized)) ?? null
    if (rule) target = rule.target
  }
  const resolved = catalogId(target)
  return { model, target, rule, ...(resolved ? { resolved } : {}) }
})
on('POST', '/system/(upgrade|revert)', () => fail(409, '演示站不能升级'))
on('GET', '/overview', (_m, q) => overview(Number(q.get('since')) || 0))
on('GET', '/live', () => tickLive())

on('GET', '/accounts', (): AccountList => ({
  accounts: accounts.map(accountView), concurrency_defaults: concurrencyDefaults(), low_quota: scheduling.low_quota,
  quota_refresh: scheduling.quota_refresh, reset_credit_auto: scheduling.reset_credit_auto,
}))
on('POST', '/accounts/(\\d+)/(enable|disable)', (m) => {
  const a = findAccount(Number(m[1]))
  a.status = m[2] === 'enable' ? 'enabled' : 'disabled'
  if (a.status === 'enabled') a.disabled_reason = undefined
  return ok
})
on('DELETE', '/accounts/(\\d+)', (m) => {
  findAccount(Number(m[1]))
  accounts = accounts.filter((a) => a.id !== Number(m[1]))
  return ok
})
on('PUT', '/accounts/(\\d+)/settings', (m, _q, b) => {
  const a = findAccount(Number(m[1]))
  if (b.max_concurrency !== undefined) a.max_concurrency = Math.max(0, Number(b.max_concurrency) || 0)
  if (b.group_id !== undefined) a.group_id = groupIdOrFail(Number(b.group_id) || 0)
  if (b.tags !== undefined) a.tags = demoTags(b.tags as string[])
  if (b.profile !== undefined) a.profile = profileOrFail(String(b.profile))
  if (b.auto_reset_credits !== undefined) {
    const v = String(b.auto_reset_credits)
    if (v !== '' && v !== 'on' && v !== 'off') fail(400, 'auto_reset_credits must be on, off or empty')
    a.auto_reset_credits = v as AutoReset
  }
  if (b.use_credits !== undefined) a.use_credits = Boolean(b.use_credits)
  return { account: accountView(a) }
})
on('PUT', '/accounts/(\\d+)/proxy', (m, _q, b) => {
  const id = Number(b.proxy_id) || 0
  if (id) findProxy(id)
  findAccount(Number(m[1])).proxy_id = id
  return ok
})
on('POST', '/accounts/(\\d+)/sync', (m) => {
  const a = findAccount(Number(m[1]))
  a.synced_at = a.models_refreshed_at = Date.now()
  return { account: accountView(a) }
})
// 容量预测：按套餐给一个每周容量（Pro 档约 6 倍），已用比例取每周窗口；已用不到 5% 的没法预测，不到 10% 标初步；
// 每月按每周 × 30/7 折算。费用按每百万 Token 约 $2.7。
on('GET', '/accounts/(\\d+)/quota-forecast', (m) => {
  const a = findAccount(Number(m[1]))
  const w = (a.quota ?? []).find((x) => !x.models?.length && (x.period_ms ?? 0) >= 7 * DAY && x.reset_at)
  const weekly = (a.tier === 'ultra' ? 420e6 : 68e6) * (0.9 + (a.id % 5) / 20)
  const used = w ? 1 - w.remaining : 0
  const reason = !w ? '没有每周或更长的额度窗口' : used < 0.05 ? '已用不到 5%，暂时没法预测' : ''
  const source = w && {
    name: w.name, period_ms: w.period_ms ?? 0, used, reset_at: w.reset_at ?? 0, observed_at: a.quota_refreshed_at,
    tokens: Math.round(weekly * used), cost_nanos: Math.round(weekly * used * 2700),
  }
  const one = (period: QuotaForecast['period'], days: number, factor: number): QuotaForecast => ({
    period, days, extrapolated: factor !== 1, source: source || null, tokens: reason ? 0 : Math.round(weekly * factor),
    cost_nanos: reason ? null : Math.round(weekly * factor * 2700), cost_incomplete: false, preliminary: !reason && used < 0.1, reason,
  })
  return { forecasts: [one('week', 7, 1), one('month', 30, 30 / 7)] }
})
on('GET', '/accounts/(\\d+)/reset-credits', (m) => {
  const a = findAccount(Number(m[1]))
  return { credits: resetCredits.get(a.id) ?? [], available: a.reset_credits ?? 0 }
})
// 用卡：同一个幂等键用过的回 already_redeemed；额度窗口都是满的回 nothing_to_reset（卡不扣）；否则额度回满。
on('POST', '/accounts/(\\d+)/reset-credits/use', async (m, _q, b) => {
  const a = findAccount(Number(m[1]))
  const key = String(b.key ?? '')
  if (!/^[A-Za-z0-9-]{8,64}$/.test(key)) return fail(400, 'key must be 8-64 letters, digits or hyphens')
  await sleep(between(600, 1200))
  const done = (outcome: ResetOutcome) => ({ outcome, account: accountView(a) })
  if (resetKeys.has(key)) return done('already_redeemed')
  const card = (resetCredits.get(a.id) ?? []).find((c) => c.status === 'available' && (!b.credit_id || c.id === b.credit_id))
  if (!card) return done('no_credit')
  if ((a.quota ?? []).every((w) => w.remaining >= 1)) return done('nothing_to_reset')
  card.status = 'redeemed'
  resetKeys.add(key)
  a.reset_credits = Math.max(0, (a.reset_credits ?? 1) - 1)
  a.quota = (a.quota ?? []).map((w) => ({ ...w, remaining: 1 }))
  a.quota_refreshed_at = Date.now()
  a.cooldowns = a.cooldowns.filter((c) => c.reason !== 'quota_exhausted')
  return done('reset')
})
on('POST', '/accounts/(\\d+)/test', async (m, _q, b): Promise<ProbeResult> => {
  findAccount(Number(m[1]))
  const latency = between(700, 1600)
  await sleep(latency)
  return { ok: true, model: String(b.model || catalog.models[0]?.id || ''), status: 200, reply: '你好！这是演示站的模拟回复，没有真的调用上游。', latency_ms: latency }
})
// 检测被停用的账号：演示站不调上游，第一个算已恢复并启用，其余仍被停用。
on('POST', '/accounts/recheck-banned', async () => {
  const banned = accounts.filter((a) => a.status !== 'enabled' && a.disabled_reason === REASON_SUSPENDED)
  await sleep(between(900, 1800))
  const results = banned.map((a, i) => {
    if (i === 0) {
      a.status = 'enabled'
      a.disabled_reason = ''
    }
    return { id: a.id, email: a.email, result: i === 0 ? 'unbanned' : 'banned', model: catalog.models[0]?.id, status: i === 0 ? 200 : 403 }
  })
  return { results }
})
// --- 降智检测 ---

// 演示站不调上游：答题结果按账号编：Dave 推理被压短、常答错（模拟降智），Bob 偶尔推理偏短，Free 新号偶尔限流，其余
// 基本答对；推理 Token 随推理强度变。每道题 1～3 秒答完，同时最多 3 个账号，同服务端的规则（停用、冷却跳过，限流后
// 这个账号剩下的题不问，结束时按题写推理 Token 中位数）。
const CANDY_PROMPT =
  '不使用任何外部工具回答以下问题：\n\n在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。' +
  '现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的' +
  '苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）\n\n' +
  '        苹果味  桃子味  西瓜味\n圆形       7      9      8\n五角星形   7      6      4\n'
const quizBuiltin: QuizQuestion[] = [{ id: 'candy', name: '糖果题', prompt: CANDY_PROMPT, answer: '21', match: 'contains', builtin: true }]
let quizBank: QuizQuestion[] = []
const quizQuestions = () => [...quizBuiltin, ...quizBank]
// quizLog 是各账号的答题记录（新的在前，最多 50 条）。
const quizLog = new Map<number, QuizResult[]>()
let quizJob: QuizJob | null = null
// quizPending 是还没答完的账号：true 正在答，false 排队。
const quizPending = new Map<number, boolean>()
let nextQuizId = 1
const effortScale: Record<string, number> = { low: 0.3, medium: 0.6, high: 1, xhigh: 1.6, max: 2.2 }

// 糖果题的回答照真实回答的样子：先给结论，再分点讲理由，带 Markdown 和公式。
const CANDY_RIGHT =
  '最少取出 **21 个**。\n\n取法：利用手感区分形状，取出：\n\n- 圆形糖果 9 个\n- 五角星形糖果 12 个\n\n' +
  '五角星形里非苹果味只有 \\(6+4=10\\) 个，取 12 个必定有五角星苹果味；非桃子味只有 \\(7+4=11\\) 个，必定有五角星桃子味。' +
  '圆形西瓜味只有 8 个，取 9 个圆形必定有圆形苹果味或桃子味，和五角星形的另一种口味配成一对。'
const CANDY_WRONG =
  '最少需要取出 **29 个**糖果。\n\n理由：满足条件的组合是圆形苹果味 + 五角星形桃子味，或五角星形苹果味 + 圆形桃子味。' +
  '为了尽可能多拿糖却仍不满足条件：\n\n1. 圆形苹果味（7 个）与五角星形桃子味（6 个）最多拿较多的一类，即 7 个；\n' +
  '2. 五角星形苹果味（7 个）与圆形桃子味（9 个）最多拿 9 个；\n3. 西瓜味不影响条件，可以全部拿走：\\(8+4=12\\) 个。\n\n' +
  '因此最多 \\(7+9+12=28\\) 个仍不满足，再取 1 个即可，共 29 个。'
function quizAnswer(a: DemoAccount, q: QuizQuestion, model: string, effort: string, at: number, batch: number): QuizResult {
  const base = Math.round(between(2600, 4200) * (effortScale[effort] ?? 1))
  const r: QuizResult = {
    id: nextQuizId++, account_id: a.id, batch_id: batch, created_at: at, question: q.id, question_name: q.name, expected: q.answer, model,
    effort, outcome: 'correct', input_tokens: between(180, 260), output_tokens: 0, reasoning_tokens: base, duration_ms: between(9000, 38000),
    request_id: hex(16),
  }
  const wrongAnswer = q.id === 'candy' ? weighted([[CANDY_WRONG, 3], ['最少需要取出 **17 个**。', 1], ['答案是 22。', 1]]) : '不确定。'
  if (a.tier === 'free' && rand() < 0.25) {
    return { ...r, outcome: 'failed', reasoning_tokens: 0, input_tokens: 0, duration_ms: between(300, 900), status: 429, error_kind: 'rate_limit', error: 'Rate limit reached, please try again later.' }
  }
  if (a.id === 4) {
    r.reasoning_tokens = between(480, 560)
    r.duration_ms = between(3000, 6000)
    if (rand() < 0.7) r.outcome = 'wrong'
  } else if (a.id === 2 && rand() < 0.3) {
    r.reasoning_tokens = between(500, 700)
  } else if (rand() < 0.05) {
    r.outcome = 'wrong'
  }
  r.answer = r.outcome === 'correct' ? (q.id === 'candy' ? CANDY_RIGHT : q.answer) : wrongAnswer
  r.output_tokens = r.reasoning_tokens + between(10, 40)
  return r
}
// QUIZ_KEY_ID 是降智检测记进用量时的密钥 ID（同服务端 relay.QuizKeyID）。
const QUIZ_KEY_ID = -1
// quizUsage 是一次答题的用量记录：非流式、不属于任何真实的 Key，请求 ID 和答题记录对得上。
function quizUsage(r: QuizResult): UsageRecord {
  const ok = r.outcome !== 'failed'
  const price = ok ? priceOf(r.model, '') : null
  const tokens = { prompt: r.input_tokens, cached: 0, write: 0, output: r.output_tokens, searches: 0 }
  const cost = price ? demoCost(price, tokens) : undefined
  const account = accounts.find((a) => a.id === r.account_id)
  return {
    id: nextUsageId++, request_id: r.request_id ?? hex(16), api_key_id: QUIZ_KEY_ID, account_id: r.account_id, protocol: 'openai_responses',
    request_model: r.model, resolved_model: r.model, upstream_model: '', reasoning: r.effort ?? '', service_tier: '',
    prompt_tokens: r.input_tokens, output_tokens: r.output_tokens, cached_tokens: ok ? 0 : null, cache_write_tokens: null, cache_write_long_tokens: null,
    thoughts_tokens: null, web_search_calls: 0, image_tokens: 0, total_tokens: r.input_tokens + r.output_tokens, credits: false,
    status_code: ok ? 200 : (r.status ?? 502), stream: false, first_token_ms: ok ? r.duration_ms - 20 : null, latency_ms: r.duration_ms,
    created_at: r.created_at, client_ip: '', user_agent: '',
    detail: {
      attempts: [{ try: 1, account_id: r.account_id, account: account?.email ?? '', model: r.model, status: ok ? 200 : r.status, result: ok ? 'success' : (r.error_kind ?? 'server_error'), duration_ms: r.duration_ms, ...(ok ? {} : { error: r.error }) }],
      cost,
      stop_reason: ok ? 'completed' : undefined,
      transport: { upstream: 'HTTP/2.0' },
    },
    cost_nanos: cost?.nanos ?? null,
  }
}
function addQuizResult(r: QuizResult) {
  usage.push(quizUsage(r))
  quizLog.set(r.account_id, [r, ...(quizLog.get(r.account_id) ?? [])].slice(0, 50))
}
// quizMedians 按题写一次检测里有效回答的推理 Token 中位数（至少 3 条）。
function quizMedians(batch: number) {
  const groups = new Map<string, QuizResult[]>()
  for (const list of quizLog.values()) {
    for (const r of list) {
      if (r.batch_id !== batch || r.outcome === 'failed') continue
      groups.set(r.question, [...(groups.get(r.question) ?? []), r])
    }
  }
  for (const list of groups.values()) {
    if (list.length < 3) continue
    const v = list.map((r) => r.reasoning_tokens).sort((x, y) => x - y)
    const n = v.length
    const median = n % 2 ? v[(n - 1) / 2]! : Math.floor((v[n / 2 - 1]! + v[n / 2]!) / 2)
    for (const r of list) r.reasoning_median = median
  }
}
// 开场的记录：每 6 小时检测一次、每次答 3 遍，Alice 答对，Bob 偶尔推理偏短，Dave 推理偏短、多半答错（疑似降智）。
for (const [id, n] of [[1, 6], [2, 6], [4, 5]] as const) {
  const a = accounts.find((x) => x.id === id)!
  for (let i = n; i > 0; i--) {
    const batch = start - i * 6 * HOUR
    let at = batch
    for (let run = 0; run < 3; run++) {
      at += between(10, 40) * 1000
      addQuizResult(quizAnswer(a, quizBuiltin[0]!, demoModels.main.id, 'high', at, batch))
    }
  }
}
// 开场记录的推理 Token 中位数：按正常的账号算（Alice，再当作同一次检测里还有两个正常账号），不让 Bob、Dave 偏短的回答
// 把中位数拉低。
for (let i = 6; i > 0; i--) {
  const batch = start - i * 6 * HOUR
  const list = [...quizLog.values()].flat().filter((r) => r.batch_id === batch)
  const normal = list.filter((r) => r.account_id === 1).map((r) => r.reasoning_tokens)
  const v = [...normal, between(2600, 4200), between(2600, 4200)].sort((x, y) => x - y)
  for (const r of list) r.reasoning_median = v[Math.floor(v.length / 2)]
}

function quizView(): QuizJob | null {
  if (!quizJob) return null
  const running: number[] = []
  const queued: number[] = []
  for (const [id, on] of quizPending) (on ? running : queued).push(id)
  return { ...quizJob, running: running.sort((x, y) => x - y), queued: queued.sort((x, y) => x - y) }
}
on('GET', '/quiz', () => {
  const recent: Record<string, QuizResult[]> = {}
  for (const [id, list] of quizLog) {
    if (list.length && accounts.some((a) => a.id === id)) recent[id] = list.slice(0, 10).map((r) => ({ ...r, answer: r.answer?.slice(0, 120) }))
  }
  return { job: quizView(), questions: quizQuestions(), recent }
})
on('POST', '/quiz', (_m, _q, b) => {
  if (quizJob && !quizJob.finished_at) fail(409, '已有检测在进行，等它结束或停止后再开始')
  const ids = [...new Set((b.account_ids as number[]) ?? [])]
  const all = quizQuestions()
  const questions = [...new Set((b.questions as string[]) ?? [])].map((id) => all.find((q) => q.id === id) ?? fail(400, '题库里没有这道题，刷新后再试'))
  const model = String(b.model ?? '').trim()
  const effort = String(b.effort ?? '').trim()
  const runs = Number(b.runs) || 0
  if (!ids.length) fail(400, '没有选账号')
  if (!questions.length) fail(400, '没有选题目')
  if (!model) fail(400, '没有选模型')
  if (runs < 1 || runs > 10) fail(400, '每道题答 1～10 次')
  if (ids.length * questions.length * runs > 1000) fail(400, '一次最多答 1000 道题（账号数 × 题数 × 次数）')
  const batch = ids.length > 1
  const skips: { id: number; reason: string }[] = []
  const targets: DemoAccount[] = []
  for (const id of ids) {
    const a = accounts.find((x) => x.id === id)
    let reason = ''
    if (!a) reason = '账号不存在'
    else if (!a.models.some((m) => m.id === model)) reason = '模型目录里没有这个模型'
    else if (batch && a.status !== 'enabled') reason = '已停用'
    else if (batch && a.cooldowns.some((c) => c.model === model && c.until > Date.now())) reason = '这个模型在冷却'
    if (reason) skips.push({ id, reason })
    else targets.push(a!)
  }
  if (!targets.length) {
    if (skips.length === 1) fail(400, '不能检测：' + skips[0]!.reason)
    const count = new Map<string, number>()
    for (const s of skips) count.set(s.reason, (count.get(s.reason) ?? 0) + 1)
    fail(400, '选中的账号都不能检测：' + [...count].map(([r, n]) => `${n} 个${r}`).join('、'))
  }
  const now = Date.now()
  const job: QuizJob = {
    id: now, started_at: now, model, effort, total: targets.length * questions.length * runs, correct: 0, wrong: 0, failed: 0, skipped: 0,
    running: [], queued: [], skipped_accounts: skips.length ? skips : undefined,
  }
  quizJob = job
  quizPending.clear()
  for (const a of targets) quizPending.set(a.id, false)
  const queue = [...targets]
  const worker = async () => {
    for (let a = queue.shift(); a; a = queue.shift()) {
      quizPending.set(a.id, true)
      let left = questions.length * runs
      answer: for (let i = 0; i < runs; i++) {
        for (const q of questions) {
          if (job.stopping) break answer
          await sleep(between(1000, 3000))
          const r = quizAnswer(a, q, model, effort, Date.now(), job.id)
          addQuizResult(r)
          left--
          job[r.outcome]++
          if (r.outcome === 'failed') break answer
        }
      }
      job.skipped += left
      quizPending.delete(a.id)
    }
  }
  void Promise.all(Array.from({ length: Math.min(3, targets.length) }, worker)).then(() => {
    quizMedians(job.id)
    job.finished_at = Date.now()
  })
  return quizView()
})
on('POST', '/quiz/stop', () => {
  if (!quizJob) fail(404, '没有在进行的检测')
  if (!quizJob!.finished_at) quizJob!.stopping = true
  return quizView()
})
on('PUT', '/quiz/questions', (_m, _q, b) => {
  const list = ((b.questions as QuizQuestion[]) ?? []).map((q) => ({
    id: q.id || `q${hex(8)}`, name: String(q.name ?? '').trim(), prompt: String(q.prompt ?? '').trim(), answer: String(q.answer ?? '').trim(),
    match: q.match,
  }))
  if (list.length > 20) fail(400, '题库最多 20 道题')
  list.forEach((q, i) => {
    if (!q.name || !q.prompt || !q.answer) fail(400, `第 ${i + 1} 道题的名称、题目、答案都要填`)
    if (q.match !== 'contains' && q.match !== 'exact') fail(400, `第 ${i + 1} 道题的判定方式不对`)
  })
  quizBank = list
  return { questions: quizQuestions() }
})
on('GET', '/accounts/(\\d+)/quiz', (m) => ({ results: quizLog.get(Number(m[1])) ?? [] }))
on('DELETE', '/accounts/(\\d+)/quiz', (m) => {
  quizLog.delete(Number(m[1]))
  return ok
})
on('GET', '/accounts/(\\d+)/stats', (m, q) => accountStats(Number(m[1]), Number(q.get('since')) || 0))
on('POST', '/accounts/batch', (_m, _q, b) => {
  const ids = new Set((b.ids as number[]) ?? [])
  const selected = accounts.filter((x) => ids.has(x.id))
  if (b.action === 'set_group') {
    const id = groupIdOrFail(Number(b.group_id) || 0)
    for (const a of selected) a.group_id = id
    return ok
  }
  if (b.action === 'set_quota') {
    const patch = (b.quota ?? {}) as Record<string, { limit?: number; open_model?: string }>
    if (!Object.keys(patch).length) return fail(400, 'quota: nothing to change')
    for (const [name, p] of Object.entries(patch)) {
      if (!name) return fail(400, `quota: invalid window name ""`)
      if (p.limit !== undefined && (!Number.isInteger(p.limit) || p.limit < 0 || p.limit > 100)) return fail(400, '调度上限应在 0～100 之间（0 表示不设）')
      if (p.open_model !== undefined && p.open_model.trim() !== p.open_model) return fail(400, '开窗模型名无效')
    }
    for (const a of selected) {
      for (const [name, p] of Object.entries(patch)) {
        const cur = { ...a.quota_settings[name] }
        if (p.limit !== undefined) cur.limit = p.limit || undefined
        if (p.open_model !== undefined) cur.open_model = p.open_model || undefined
        if (cur.limit || cur.open_model) a.quota_settings[name] = cur
        else delete a.quota_settings[name]
      }
    }
    return ok
  }
  if (b.action === 'add_tags' || b.action === 'remove_tags') {
    const tags = demoTags((b.tags as string[]) ?? [])
    if (!tags.length) return fail(400, '请填写标签')
    const lower = tags.map((t) => t.toLowerCase())
    if (b.action === 'remove_tags') {
      for (const a of selected) a.tags = a.tags.filter((t) => !lower.includes(t.toLowerCase()))
      return ok
    }
    const next = selected.map((a) => [...a.tags, ...tags.filter((t) => !a.tags.some((x) => x.toLowerCase() === t.toLowerCase()))])
    if (next.some((t) => t.length > 10)) return fail(400, '有账号加上这些标签后超过 10 个，没有加')
    selected.forEach((a, i) => (a.tags = next[i]))
    return ok
  }
  for (const a of selected) {
    if (b.action === 'enable') a.status = 'enabled'
    if (b.action === 'disable') a.status = 'disabled'
    if (b.action === 'sync') a.synced_at = a.models_refreshed_at = Date.now()
  }
  if (b.action === 'delete') accounts = accounts.filter((a) => !ids.has(a.id))
  return ok
})
on('POST', '/accounts/assign-proxy', (_m, _q, b) => {
  const ids = new Set((b.ids as number[]) ?? [])
  let assigned = 0
  let skipped = 0
  for (const a of accounts.filter((x) => ids.has(x.id))) {
    if (b.mode === 'none') a.proxy_id = 0
    else if (b.mode === 'proxy') a.proxy_id = Number(b.proxy_id) || 0
    else if (a.proxy_id) {
      skipped++
      continue
    } else {
      const free = proxies.find((p) => p.status === 'enabled' && !accounts.some((x) => x.proxy_id === p.id))
      if (!free) {
        skipped++
        continue
      }
      a.proxy_id = free.id
    }
    assigned++
  }
  return { assigned, skipped }
})
on('POST', '/accounts/import', (_m, _q, b): ImportResult => {
  if (!String(b.credential ?? '').trim()) fail(400, '请填写凭据')
  const id = nextAccountId++
  const proxy = b.proxy as { mode?: string; proxy_id?: number } | undefined
  let proxyId = 0
  if (proxy?.mode === 'proxy') proxyId = Number(proxy.proxy_id) || 0
  if (proxy?.mode === 'auto') proxyId = proxies.find((p) => p.status === 'enabled' && !accounts.some((x) => x.proxy_id === p.id))?.id ?? 0
  const a = newAccount(id, `demo-user-${id}@example.com`, `Demo User ${id}`, proxyId, { created_at: Date.now(), synced_at: Date.now(), models_refreshed_at: Date.now() })
  accounts.push(a)
  return { account: accountView(a), created: true, reenabled: false }
})
const noOAuth = () => fail(400, `演示站不能真的登录 ${upstreamAccount}，可以在"粘贴凭据"里随便填一行令牌体验添加账号`)
on('POST', '/accounts/oauth/start', noOAuth)
on('POST', '/accounts/oauth/complete', noOAuth)

const groupView = (g: DemoGroup): AccountGroup => ({
  ...g, updated_at: g.created_at,
  accounts: accounts.filter((a) => a.group_id === g.id).length, keys: keys.filter((k) => k.group_ids.includes(g.id)).length,
})
function groupIdOrFail(id: number): number {
  if (id && !groups.some((g) => g.id === id)) fail(404, '分组不存在，可能已被删除，刷新后再试')
  return id
}
function groupNameOrFail(raw: unknown, except = 0): string {
  const name = String(raw ?? '').trim()
  if (!name) fail(400, '请填写分组名称')
  if ([...name].length > 32) fail(400, '分组名称最多 32 个字')
  if (groups.some((g) => g.id !== except && g.name.toLowerCase() === name.toLowerCase())) fail(409, '已有同名分组')
  return name
}
// demoTags 和服务端一样：去空白、不分大小写去重，每个最多 20 字、最多 10 个。
function demoTags(raw: string[]): string[] {
  const out: string[] = []
  for (const t of raw.map((x) => String(x).trim())) {
    if (!t || out.some((x) => x.toLowerCase() === t.toLowerCase())) continue
    if ([...t].length > 20) fail(400, `标签最多 20 个字：${t}`)
    out.push(t)
  }
  if (out.length > 10) fail(400, '一个账号最多 10 个标签')
  return out
}
on('GET', '/account-groups', () => ({ groups: groups.map(groupView) }))
on('POST', '/account-groups', (_m, _q, b) => {
  const g: DemoGroup = { id: nextGroupId++, name: groupNameOrFail(b.name), created_at: Date.now() }
  groups.push(g)
  return { group: groupView(g) }
})
on('PUT', '/account-groups/(\\d+)', (m, _q, b) => {
  const g = groups.find((x) => x.id === Number(m[1])) ?? fail(404, '分组不存在，可能已被删除，刷新后再试')
  g.name = groupNameOrFail(b.name, g.id)
  return { group: groupView(g) }
})
on('DELETE', '/account-groups/(\\d+)', (m) => {
  const id = Number(m[1])
  groupIdOrFail(id)
  const using = keys.filter((k) => k.group_ids.includes(id))
  if (using.length) fail(409, `这些 API Key 限定了这个分组：${using.map((k) => k.name || k.prefix).join('、')}，先在 Key 里去掉它`)
  groups = groups.filter((g) => g.id !== id)
  for (const a of accounts) if (a.group_id === id) a.group_id = 0
  return ok
})
// 标签全局改名、删除，不分大小写；改成账号已有的标签时合并，位置不变。
on('POST', '/account-tags/rename', (_m, _q, b) => {
  const from = String(b.from ?? '').trim().toLowerCase()
  const to = demoTags([String(b.to ?? '')])[0] ?? fail(400, '请填写新的标签名')
  const users = accounts.filter((a) => a.tags.some((t) => t.toLowerCase() === from))
  if (!from || !users.length) fail(404, '没有账号带这个标签')
  for (const a of users) {
    const merge = a.tags.some((t) => t.toLowerCase() === to.toLowerCase() && t.toLowerCase() !== from)
    a.tags = merge ? a.tags.filter((t) => t.toLowerCase() !== from) : a.tags.map((t) => (t.toLowerCase() === from ? to : t))
  }
  return { affected: users.length }
})
on('POST', '/account-tags/delete', (_m, _q, b) => {
  const tag = String(b.tag ?? '').trim().toLowerCase()
  const users = accounts.filter((a) => a.tags.some((t) => t.toLowerCase() === tag))
  if (!tag || !users.length) fail(404, '没有账号带这个标签')
  for (const a of users) a.tags = a.tags.filter((t) => t.toLowerCase() !== tag)
  return { affected: users.length }
})

on('GET', '/keys', () => ({ keys: keys.map(keyView) }))
function keySettings(b: Body): ApiKeySettings {
  const name = String(b.name ?? '').trim()
  if (!name) fail(400, 'name is required')
  const count = (v: unknown, max: number, label: string) => {
    const n = Number(v ?? 0)
    if (!Number.isInteger(n) || n < 0 || n > max) fail(400, `${label}应在 0～${max} 之间`)
    return n
  }
  return {
    max_concurrency: count(b.max_concurrency, 1000, '并发上限'),
    rpm: count(b.rpm, 100_000, '每分钟请求数'),
    name, expires_at: Number(b.expires_at) || 0, token_limit: Math.max(0, Number(b.token_limit) || 0),
    token_period: (b.token_period as ApiKeySettings['token_period']) ?? '', allowed_models: (b.allowed_models as string[]) ?? [],
    group_ids: [...new Set(((b.group_ids as number[]) ?? []).map((id) => groupIdOrFail(Number(id))))].sort((x, y) => x - y),
  }
}
on('POST', '/keys', (_m, _q, b) => {
  const secret = `codex-demo${hex(24)}`
  keys.push({ id: nextKeyId++, ...keySettings(b), prefix: secret.slice(0, 8), status: 'enabled', created_at: Date.now(), last_used_at: 0 })
  return { secret }
})
on('PUT', '/keys/(\\d+)', (m, _q, b) => {
  Object.assign(findKey(Number(m[1])), keySettings(b))
  return ok
})
on('POST', '/keys/(\\d+)/(enable|disable)', (m) => {
  findKey(Number(m[1])).status = m[2] === 'enable' ? 'enabled' : 'disabled'
  return ok
})
on('DELETE', '/keys/(\\d+)', (m) => {
  findKey(Number(m[1]))
  keys = keys.filter((k) => k.id !== Number(m[1]))
  return ok
})
on('GET', '/keys/(\\d+)/stats', (m, q) => keyStats(Number(m[1]), Number(q.get('since')) || 0))
on('GET', '/models', () => catalog.model_names)

on('GET', '/proxies', () => proxyList())
on('POST', '/proxies', (_m, _q, b) => {
  const results: ProxyAddResult[] = []
  for (const raw of String(b.text ?? '').split('\n')) {
    const line = raw.trim()
    if (!line) continue
    const host = line.replace(/^[a-z0-9]+:\/\//i, '').replace(/^.*@/, '')
    if (!/^[\w.-]+:\d{2,5}$/.test(host)) {
      results.push({ line, status: 'invalid', message: '认不出地址，写成 host:port 或 协议://用户名:密码@host:port' })
      continue
    }
    if (proxies.some((p) => p.host === host)) {
      results.push({ line, status: 'duplicate' })
      continue
    }
    const id = nextProxyId++
    const scheme = ((line.match(/^([a-z0-9]+):\/\//i)?.[1] ?? b.scheme ?? 'http') as string).toLowerCase() as ProxyScheme
    proxies.push({
      id, name: host, scheme, host, status: 'enabled', egress_ip: host.split(':')[0], egress_country: 'US', egress_region: 'Virginia',
      egress_city: 'Ashburn', egress_org: 'AS64502 Example Transit', timezone: '', egress_timezone: 'America/New_York',
      connect_ms: between(20, 120), latency_ms: between(30, 160), egress_changed_at: 0,
      checked_at: Date.now(), created_at: Date.now(),
    })
    results.push({ line, status: 'added', id })
  }
  return { results }
})
on('PUT', '/proxies/(\\d+)', (m, _q, b) => {
  const p = findProxy(Number(m[1]))
  p.name = String(b.name ?? '').trim() || p.name
  const url = String(b.url ?? '').trim()
  if (url) p.host = url.replace(/^[a-z0-9]+:\/\//i, '').replace(/^.*@/, '')
  if (b.scheme) p.scheme = b.scheme as ProxyScheme
  if (typeof b.timezone === 'string') p.timezone = b.timezone.trim()
  return proxyList()
})
on('DELETE', '/proxies/(\\d+)', (m) => {
  const id = Number(m[1])
  findProxy(id)
  if (accounts.some((a) => a.proxy_id === id)) fail(409, 'proxy is still bound to accounts')
  proxies = proxies.filter((p) => p.id !== id)
  return proxyList()
})
on('POST', '/proxies/rename', (_m, _q, b) => {
  const items = ((b.items as { id: number; name: string }[]) ?? []).map((it) => ({ p: findProxy(it.id), name: String(it.name ?? '').trim() }))
  if (!items.length || items.some((it) => !it.name)) fail(400, '名称不能为空')
  for (const it of items) it.p.name = it.name
  return proxyList()
})
on('POST', '/proxies/(enable|disable)', (m, _q, b) => {
  const ids = new Set((b.ids as number[]) ?? [])
  for (const p of proxies) if (ids.has(p.id)) p.status = m[1] === 'enable' ? 'enabled' : 'disabled'
  return proxyList()
})
on('GET', '/proxies/traffic', () => ({ proxies: proxies.map(proxyTraffic) }))
on('GET', '/proxies/(\\d+)/traffic', (m, q) => {
  const p = findProxy(Number(m[1]))
  const n = Number(q.get('days') ?? 30)
  if (!Number.isInteger(n) || n < 1 || n > 90) fail(400, 'days 应为 1～90')
  return { traffic: proxyTraffic(p), days: trafficDays(p, n) }
})
on('PUT', '/proxies/(\\d+)/traffic', (m, _q, b) => {
  const t = trafficOf(findProxy(Number(m[1])))
  const day = Number(b.cycle_day)
  if (!Number.isInteger(day) || day < 1 || day > 31) fail(400, '重置日应为 1～31 号')
  t.cycle_day = day
  return null
})
on('POST', '/proxies/(\\d+)/traffic/reset', (m) => {
  const t = trafficOf(findProxy(Number(m[1])))
  t.reset_at = Date.now()
  t.reset = { ...(t.hours.get(floorHour(t.reset_at)) ?? { up: 0, down: 0 }) }
  return null
})
on('POST', '/proxies/check', async (_m, _q, b) => {
  await sleep(between(600, 1200))
  const ids = new Set((b.ids as number[]) ?? [])
  for (const p of proxies) {
    if (!ids.has(p.id)) continue
    p.checked_at = Date.now()
    if (p.check_error) continue
    p.connect_ms = Math.max(5, p.connect_ms + between(-8, 8))
    p.latency_ms = Math.max(10, p.latency_ms + between(-12, 12))
  }
  return proxyList()
})

// 用量里出现过的请求模型，按请求数从多到少（用量页搜索的候选）。
on('GET', '/usage/models', (_m, q) => {
  const since = Number(q.get('since')) || 0
  const counts = new Map<string, number>()
  for (const r of usage) if (r.created_at >= since && r.request_model) counts.set(r.request_model, (counts.get(r.request_model) ?? 0) + 1)
  return { models: [...counts].sort((a, b) => b[1] - a[1]).map(([model, requests]) => ({ model, requests })) }
})
// filterUsage 按用量页的条件筛选记录（记录列表和统计共用），同服务端：since、until，状态、类型、接口、请求 ID、模型、账号、Key。
function filterUsage(q: URLSearchParams): UsageRecord[] {
  const since = Number(q.get('since')) || 0
  const until = Number(q.get('until')) || 0
  const status = q.get('status')
  const stream = q.get('stream')
  const protocol = q.get('protocol')
  const requestId = q.get('request_id')
  const model = q.get('model')
  const accountId = Number(q.get('account_id')) || 0
  const keyParam = q.get('api_key_id')
  const keyId = keyParam ? Number(keyParam) : null
  return usage
    .filter((r) => r.created_at >= since && (!until || r.created_at < until))
    .filter((r) => {
      const ok = r.status_code >= 200 && r.status_code < 300
      const src = failureSource(r)
      switch (status) {
        case 'success':
          return ok
        case 'error':
          return !ok
        case 'upstream':
          return src === 'upstream'
        case 'local':
          return !!src && src !== 'upstream'
        default:
          return true
      }
    })
    .filter((r) => !stream || (stream === 'stream') === r.stream)
    .filter((r) => !protocol || r.protocol === protocol)
    .filter((r) => !requestId || r.request_id.startsWith(requestId))
    .filter((r) => !model || r.request_model === model || r.resolved_model === model)
    .filter((r) => !accountId || r.account_id === accountId)
    .filter((r) => keyId === null || r.api_key_id === keyId)
}
on('GET', '/usage/logs', (_m, q) => {
  const list = filterUsage(q).sort((a, b) => b.created_at - a.created_at)
  const offset = Number(q.get('offset')) || 0
  const limit = Number(q.get('limit')) || 50
  return { records: list.slice(offset, offset + limit).map(logView), total: list.length }
})
// 统计卡片：筛选后的合计和全部累计（含演示的已清理部分）。
on('GET', '/usage/summary', (_m, q) => ({ summary: summarize(filterUsage(q)), totals: demoTotals() }))
on('GET', '/usage/logs/(\\d+)', (m) => {
  const r = usage.find((x) => x.id === Number(m[1])) ?? fail(404, 'record not found')
  const quiz = r.api_key_id === QUIZ_KEY_ID ? quizLog.get(r.account_id)?.find((q) => q.request_id === r.request_id) : undefined
  return { record: logView(r), ...(quiz ? { quiz } : {}) }
})
// 被拒上下文拦截：开关和两条示例记录，只在内存里。

// 失败请求的正文：开关只在内存里；"已保存"的是演示数据里标了 saved 的失败记录，下载给一份示例请求体。
let captureEnabled = false
function captureView() {
  const saved = usage.filter((r) => r.detail?.request_body === 'saved')
  return { settings: { enabled: captureEnabled }, count: saved.length, bytes: saved.length * 37 * 1024,
    max_count: 200, max_bytes: 500 << 20, per_minute: 10 }
}
on('GET', '/usage/request-bodies', () => captureView())
on('PUT', '/usage/request-bodies', (_m, _q, b) => {
  captureEnabled = !!b.enabled
  return captureView()
})
on('DELETE', '/usage/request-bodies', () => {
  for (const r of usage) if (r.detail?.request_body === 'saved') r.detail.request_body = undefined
  return captureView()
})
on('GET', '/usage/logs/(\\d+)/request-body', (m) => {
  const r = usage.find((x) => x.id === Number(m[1]))
  if (!r || r.detail?.request_body !== 'saved') fail(404, 'request body not saved or already removed')
  // 保存的是发给上游的请求体（Responses 格式，演示站给一份示例结构）
  return {
    model: r!.resolved_model,
    instructions: '（演示站的示例请求，没有真实内容）',
    input: [{ type: 'message', role: 'user', content: [{ type: 'input_text', text: '（演示站的示例请求，没有真实内容）' }] }],
    stream: true,
  }
})
on('GET', '/usage/retention', () => retentionView())
on('PUT', '/usage/retention', (_m, _q, b) => {
  const days = Number(b.days)
  if (!(days >= 32 && days <= 3650)) fail(400, 'days must be between 32 and 3650')
  retention = { enabled: !!b.enabled, days }
  return retentionView()
})
on('POST', '/usage/retention/run', () => {
  lastPurge = { at: Date.now(), days: retention.days, deleted: 0, duration_ms: between(5, 30), manual: true }
  return retentionView()
})

// planViews 是套餐列表，带上号池里各套餐的启用账号数。
function planViews(): PlanInfo[] {
  return demoPlans.map((p) => ({ ...p, accounts: accounts.filter((a) => a.status === 'enabled' && a.tier === p.id).length }))
}
on('GET', '/settings/scheduling', (): SchedulingResponse => ({ settings: scheduling, defaults: schedulingDefaults, plans: planViews() }))
on('PUT', '/settings/scheduling', (_m, _q, b): SchedulingResponse => {
  const given = b as Partial<Scheduling>
  const open = { ...scheduling, ...given }
  for (const [i, c] of open.window_open_cron.entries()) {
    const err = demoCron(c).error
    if (err) fail(400, `定时开窗的 cron 表达式无效：${open.window_open_cron.length > 1 ? `第 ${i + 1} 条：` : ''}${err}`)
  }
  if (open.window_open_enabled && (!open.window_open_cron.length || !open.window_open_model)) fail(400, '开启定时开窗时至少要有一条 cron 表达式，并选模型')
  // 给了 concurrency_plans 时整个替换，和服务端一样。
  scheduling = { ...scheduling, ...given }
  scheduling.sticky = scheduling.sticky_mode !== 'off'
  return { settings: scheduling, defaults: schedulingDefaults, plans: planViews() }
})

// 客户端画像：和服务端一样是三系统的 CLI，内置默认 Linux；UA 的版本同运维页演示数据里的官方版本。
const demoUA = (system: string) => `codex_exec/0.177.4 (${system}) xterm-256color (codex_exec; 0.177.4)`
const clientProfileList: ClientProfile[] = [
  { id: 'linux-cli', label: 'Linux · CLI', user_agent: demoUA('Debian 12.0.0; x86_64') },
  { id: 'windows-cli', label: 'Windows · CLI', user_agent: demoUA('Windows 10.0.22631; x86_64') },
  { id: 'macos-cli', label: 'macOS · CLI', user_agent: demoUA('Mac OS 15.7.2; arm64') },
]
let clientProfileDefault = 'linux-cli'
const clientProfilesView = (): ClientProfiles => ({ profiles: clientProfileList, default: clientProfileDefault })
// profileOrFail 校验画像 ID：空串表示跟随默认，认不出的报错（同服务端）。
function profileOrFail(id: string): string {
  if (id && !clientProfileList.some((p) => p.id === id)) fail(400, `codex: 未知客户端画像 "${id}"`)
  return id
}
on('GET', '/settings/client-profiles', clientProfilesView)
on('PUT', '/settings/client-profiles', (_m, _q, b) => {
  const id = String(b.default ?? '')
  if (!id) fail(400, 'codex: 未知客户端画像 ""')
  clientProfileDefault = profileOrFail(id)
  return clientProfilesView()
})

on('GET', '/settings/warmup', (): WarmupResponse => ({ settings: warmup }))
on('PUT', '/settings/warmup', (_m, _q, b): WarmupResponse => {
  warmup = { ...warmup, ...(b as Partial<Warmup>) }
  return { settings: warmup }
})

// 用量口径：下游倍率。
on('GET', '/settings/metering', (): MeteringView => ({ settings: metering }))
on('PUT', '/settings/metering', (_m, _q, b): MeteringView => {
  metering = { ...metering, ...(b as Partial<Metering>) }
  return { settings: metering }
})

// 告警通知（渠道的地址和密钥不回显，同服务端）。
on('GET', '/settings/notify', (): NotifySettingsResponse => ({ settings: notifySettings, defaults: notifyDefaults }))
on('PUT', '/settings/notify', (_m, _q, b): NotifySettingsResponse => {
  const next = b as Partial<NotifySettings>
  const days = next.plan_expiring_days
  if (days !== undefined && (!Number.isInteger(days) || days < 1 || days > 30)) fail(400, '订阅提前提醒写 1～30 天')
  notifySettings = { ...notifySettings, ...next, events: { ...notifySettings.events, ...(next.events ?? {}) } }
  return { settings: notifySettings }
})
const findChannel = (id: number) => notifyChannels.find((c) => c.id === id) ?? fail(404, '通知渠道不存在')
function channelHint(type: NotifyChannelType, b: Body): string {
  if (type === 'telegram') return `Chat ${String(b.chat_id ?? '')}`
  const url = String(b.url ?? '')
  try {
    return `${new URL(url).host}/…${url.slice(-4)}`
  } catch {
    return fail(400, 'Webhook 地址应以 http:// 或 https:// 开头')
  }
}
on('GET', '/notify/channels', () => ({ channels: notifyChannels }))
on('POST', '/notify/channels', (_m, _q, b) => {
  const type = b.type as NotifyChannelType
  const c: NotifyChannel = {
    id: Math.max(0, ...notifyChannels.map((x) => x.id)) + 1, name: String(b.name ?? '').trim() || '通知', type, enabled: b.enabled !== false,
    hint: channelHint(type, b), has_secret: !!b.secret, chat_id: type === 'telegram' ? String(b.chat_id ?? '') : undefined,
    last_sent_at: 0, last_error: '', created_at: Date.now(),
  }
  notifyChannels.push(c)
  return { channel: c }
})
on('PUT', '/notify/channels/(\\d+)', (m, _q, b) => {
  const c = findChannel(Number(m[1]))
  if (b.name !== undefined) c.name = String(b.name).trim() || c.name
  if (b.enabled !== undefined) c.enabled = Boolean(b.enabled)
  if (b.url || b.chat_id) c.hint = channelHint(c.type, { ...b, chat_id: b.chat_id ?? c.chat_id })
  if (b.chat_id !== undefined) c.chat_id = String(b.chat_id)
  if (b.secret) c.has_secret = true
  return { channel: c }
})
on('DELETE', '/notify/channels/(\\d+)', (m) => {
  const c = findChannel(Number(m[1]))
  notifyChannels.splice(notifyChannels.indexOf(c), 1)
  return ok
})
on('POST', '/notify/channels/(\\d+)/test', async (m) => {
  const c = findChannel(Number(m[1]))
  await sleep(between(300, 700))
  c.last_sent_at = Date.now()
  c.last_error = ''
  return ok
})
// 演示站不模拟封号，号池不会暂停。
on('POST', '/pool-pause/resume', () => ({ resumed: false }))

on('GET', '/prices', () => prices)
on('POST', '/prices/sync', async () => {
  await sleep(between(500, 1000))
  const now = Date.now()
  prices.status.attempt_at = now
  for (const s of prices.status.sources ?? []) s.success_at = now
  return prices
})
on('PUT', '/prices/(.+)', (m, _q, b) => {
  const model = decodeURIComponent(m[1])
  const row = prices.models.find((r) => r.model === model) ?? fail(404, 'model not found')
  // 管理端按档位传每百万 token 的美元，存成微美元（同服务端）；缓存单价留空的不存，算费用时按输入价补
  const ref = typeof b.ref === 'string' ? b.ref.trim() : ''
  if (ref) {
    // 同服务端的校验：参照的模型要有价格、不能是自己、不能也按别的模型计价；被参照的模型不能再参照别的。
    if (ref === model || !prices.targets.some((t) => t.model === ref)) fail(400, '参照的模型要有价格，不能是它自己，也不能是按别的模型计价的模型')
    if (prices.models.some((r) => refOf(r) === model)) fail(400, `有模型按 ${model} 计价，它不能再按别的模型计价`)
    row.manual = { model, source: 'manual', updated_at: Date.now(), price: { ref } }
    refreshRefs()
    return prices
  }
  const micro = (v: unknown) => Math.round((Number(v) || 0) * 1e6)
  const rates = (x: Record<string, unknown>): PriceRates => {
    const out: PriceRates = { input: micro(x.input), output: micro(x.output) }
    for (const k of ['cache_read', 'cache_write', 'cache_write_long'] as const) if (x[k] != null) out[k] = micro(x[k])
    return out
  }
  const price: Price = {}
  for (const band of bandOrder) {
    const x = b[band] as (Record<string, unknown> & { long?: Record<string, unknown> & { threshold: number } }) | null | undefined
    if (!x) continue
    price[band] = { ...rates(x), ...(x.long ? { long: { ...rates(x.long), threshold: Number(x.long.threshold) } } : {}) }
  }
  if (!Object.keys(price).length) fail(400, '至少设一个档位')
  row.manual = { model, source: 'manual', updated_at: Date.now(), price }
  refreshRefs()
  return prices
})
on('DELETE', '/prices/(.+)', (m) => {
  const row = prices.models.find((r) => r.model === decodeURIComponent(m[1])) ?? fail(404, 'model not found')
  if (!row.manual) fail(404, '这个模型没有手动设置的价格')
  row.manual = null
  refreshRefs()
  return prices
})

// 运维：指标按时间平滑地随机起伏，最近一小时每 10 秒一个点；体检按演示数据现算。
const SAMPLE = 10_000
const wave = (t: number, base: number, amp: number, period: number) => base + amp * Math.sin((t / period) * 2 * Math.PI) + amp * 0.25 * Math.sin(t / 50_000)
const demoPoint = (at: number): OpsPoint => ({
  at,
  cpu: Math.max(0.2, wave(at, 1.6, 1.1, 17 * MIN)),
  host_cpu: Math.max(1, wave(at, 9, 4, 23 * MIN)),
  mem: Math.round(wave(at, 92, 6, 31 * MIN) * 2 ** 20),
})
function demoHistory(): OpsPoint[] {
  const last = Math.floor(Date.now() / SAMPLE) * SAMPLE
  const first = last - 359 * SAMPLE
  const out: OpsPoint[] = []
  for (let at = first; at <= last; at += SAMPLE) out.push(demoPoint(at))
  return out
}
const demoDisk = () => ({ path: '/data', total: 40 * 2 ** 30, avail: Math.round(31.4 * 2 ** 30) })

function demoChecks(): OpsCheck[] {
  const ready = accounts.filter((a) => a.status === 'enabled').length
  const enabledProxies = proxies.filter((p) => p.status === 'enabled')
  const failed = enabledProxies.filter((p) => p.check_error)
  const channels = notifyChannels.filter((c) => c.enabled)
  const notify: OpsCheck =
    channels.length === 0
      ? scheduling.tos_pause
        ? { id: 'notify', level: 'warn', detail: '开了封禁保护但没有启用的通知渠道：号池暂停时收不到通知' }
        : { id: 'notify', level: 'info', detail: '没有启用的通知渠道：账号被封、没号可用时收不到通知' }
      : { id: 'notify', level: 'ok', detail: `${channels.length} 个渠道，最近发送正常` }
  return [
    { id: 'database', level: 'ok', detail: '读取 1 ms，用量记录写入正常' },
    { id: 'disk', level: 'ok', detail: '剩余 31.4 GB（共 40.0 GB 的 79%）' },
    ready
      ? { id: 'accounts', level: 'ok', detail: `可用 ${ready} 个，共 ${accounts.length} 个` }
      : { id: 'accounts', level: 'error', detail: accounts.length ? `没有可用账号：${accounts.length} 个账号都已停用或没同步` : '还没有账号，请求都会失败' },
    { id: 'pool_pause', level: 'ok', detail: scheduling.tos_pause ? '未暂停，封禁保护已开启' : '未暂停' },
    !enabledProxies.length
      ? { id: 'proxies', level: 'ok', detail: '没有启用的代理' }
      : failed.length
        ? { id: 'proxies', level: 'warn', detail: `${failed.length} 个代理最近测试没通过：${failed.map((p) => p.name).join('、')}` }
        : { id: 'proxies', level: 'ok', detail: `${enabledProxies.length} 个启用的代理最近测试都通过了` },
    { id: 'tasks', level: 'ok', detail: '运行正常' },
    { id: 'client_version', level: 'ok', detail: '请求声明 0.177.4，和官方最新一致' },
    notify,
    { id: 'admin_auth', level: 'ok', detail: '已设置管理口令' },
    { id: 'migrations', level: 'ok', detail: '数据库结构和当前程序一致' },
  ]
}
on('GET', '/ops/checks', () => ({ checks: demoChecks() }))
on('GET', '/ops/status', (): OpsStatus => {
  const history = demoHistory()
  const p = history.at(-1)!
  return {
    checks: demoChecks(),
    service: {
      version: demoVersion, deployment: 'docker', started_at: start - 3 * DAY - 5 * HOUR, go_version: 'go1.27.4', os: 'linux', arch: 'amd64', pid: 1,
      data_dir: '/data', addrs: [':8251'], gomaxprocs: 2,
    },
    metrics: {
      at: p.at,
      process: {
        cpu_percent: p.cpu, rss: p.mem, go_bytes: Math.round(p.mem * 0.55), heap_bytes: Math.round(p.mem * 0.3), goroutines: 41,
        gc_cycles: 18 + Math.floor((Date.now() - start) / 40_000), fds: 23, fd_limit: 1_048_576, cores: 2,
      },
      host: { cpus: 2, cpu_percent: p.host_cpu, load: [0.18, 0.12, 0.09], mem_total: 4 * 2 ** 30, mem_available: Math.round(2.7 * 2 ** 30), swap_total: 0, swap_free: 0 },
      limits: { mem_limit: 2 ** 30, mem_used: p.mem + 40 * 2 ** 20, cpu_limit: null },
      disk: demoDisk(),
    },
    // 数据库大小和设置页"数据"的用量记录卡片一致。
    storage: { db_bytes: retentionView().db_bytes, usage_records: usage.length, retention: { ...retention }, backup_bytes: 1_510_400, key_file: true },
    history,
    sample_interval_ms: SAMPLE,
  }
})
// 定时开窗的预览：演示站按浏览器本地时间算（不管所选时区），写法和服务端一样（五段，*、数字、范围、步长、列表）。
function demoCron(expr: string): { error?: string; match?: (d: Date) => boolean; day?: (d: Date) => boolean } {
  const parts = expr.trim().split(/\s+/)
  if (parts.length !== 5) return { error: '要有 5 段：分 时 日 月 周' }
  const ranges: [string, number, number][] = [['分', 0, 59], ['时', 0, 23], ['日', 1, 31], ['月', 1, 12], ['周', 0, 7]]
  const sets: Set<number>[] = []
  for (const [i, [name, lo, hi]] of ranges.entries()) {
    const set = new Set<number>()
    for (const item of parts[i].split(',')) {
      const [rng, stepText] = item.split('/')
      const step = stepText === undefined ? 1 : Number(stepText)
      if (!Number.isInteger(step) || step < 1) return { error: `${name}：步长 "${stepText}" 无效` }
      let [a, b] = [lo, hi]
      if (rng !== '*') {
        const m = /^(\d+)(?:-(\d+))?$/.exec(rng)
        if (!m) return { error: `${name}："${rng}" 不是数字` }
        a = Number(m[1])
        b = m[2] !== undefined ? Number(m[2]) : stepText !== undefined ? hi : a
      }
      if (a < lo || b > hi || a > b) return { error: `${name}：取值应在 ${lo}～${hi}` }
      for (let v = a; v <= b; v += step) set.add(i === 4 && v === 7 ? 0 : v)
    }
    sets.push(set)
  }
  const domStar = parts[2].startsWith('*')
  const dowStar = parts[4].startsWith('*')
  const day = (d: Date) => {
    if (!sets[3].has(d.getMonth() + 1)) return false
    const dom = sets[2].has(d.getDate())
    const dow = sets[4].has(d.getDay())
    return domStar || dowStar ? dom && dow : dom || dow
  }
  return { day, match: (d) => day(d) && sets[1].has(d.getHours()) && sets[0].has(d.getMinutes()) }
}
on('POST', '/settings/scheduling/window-open-preview', (_m, _q, b) => {
  const crons = ((b.cron as string[]) ?? []).map(demoCron)
  const bad = crons.findIndex((c) => c.error)
  if (bad >= 0) fail(400, (crons.length > 1 ? `第 ${bad + 1} 条：` : '') + crons[bad].error)
  const next: number[] = []
  const t = new Date()
  t.setSeconds(0, 0)
  t.setMinutes(t.getMinutes() + 1)
  const end = t.getTime() + 366 * DAY
  while (next.length < 3 && t.getTime() < end) {
    if (!crons.some((c) => c.day!(t))) {
      t.setHours(24, 0, 0, 0)
      continue
    }
    if (crons.some((c) => c.match!(t))) next.push(t.getTime())
    t.setMinutes(t.getMinutes() + 1)
  }
  return { next }
})

const task = (t: Partial<OpsTask> & Pick<OpsTask, 'name' | 'interval_ms'>): OpsTask => ({
  running: false, last_at: 0, last_duration_ms: 0, last_ok_at: 0, next_at: 0, runs: 0, failures: 0, streak: 0, can_run: false, ...t,
})
const demoTasks: OpsTask[] = [
  task({ name: 'quota_refresh', interval_ms: 15 * MIN, last_at: start - 90_000, last_duration_ms: 8_400, last_note: '刷新 4 个账号', last_ok_at: start - 90_000, runs: 1 }),
  task({ name: 'window_open', interval_ms: 30_000, last_at: start - 2 * HOUR, last_duration_ms: 3_200, last_note: '开窗 1 个账号', last_ok_at: start - 2 * HOUR, next_at: start + 30_000, runs: 1 }),
  task({ name: 'reset_credit', interval_ms: MIN, disabled: '没开自动使用重置卡，也没有账号单独开' }),
  task({ name: 'proxy_check', interval_ms: DAY, last_at: start - 60_000, last_duration_ms: 6_100, last_note: '测试 3 个代理，1 个没通过', last_ok_at: start - 60_000, runs: 1 }),
  task({ name: 'usage_purge', interval_ms: DAY, last_at: start - 20 * HOUR, last_duration_ms: 12, last_note: '自动清理 90 天前的记录，删除 0 条', last_ok_at: start - 20 * HOUR }),
  task({
    name: 'price_sync', interval_ms: DAY, last_at: start - 5 * HOUR, last_note: 'OpenAI 38 个价格', last_ok_at: start - 5 * HOUR,
    next_at: start + 19 * HOUR, can_run: true,
  }),
  task({ name: 'update_check', interval_ms: DAY, last_at: start - MIN, last_duration_ms: 640, last_note: `最新版本 ${demoVersion}`, last_ok_at: start - MIN, next_at: start + DAY - MIN, runs: 1, can_run: true }),
  task({
    name: 'hub_version', interval_ms: HOUR, last_at: start - 30_000, last_duration_ms: 420, last_note: '官方最新 0.177.4，请求声明 0.177.4',
    last_ok_at: start - 30_000, next_at: start + HOUR - 30_000, runs: 1, can_run: true,
  }),
]
// 每分钟、每小时检查的任务，下次检查按现在往后算；关了自动清理时用量清理停用。
function tasksView() {
  const now = Date.now()
  const nextOf: Record<string, number> = { quota_refresh: MIN - (now % MIN), proxy_check: HOUR - (now % HOUR), usage_purge: HOUR - (now % HOUR) }
  for (const t of demoTasks) {
    if (t.name in nextOf) t.next_at = now + nextOf[t.name]!
    if (t.name === 'usage_purge') t.disabled = retention.enabled ? undefined : '已关闭自动清理（设置 → 数据）'
  }
  return { tasks: demoTasks }
}
on('GET', '/ops/tasks', tasksView)
on('POST', '/ops/tasks/([a-z_]+)/run', async (m) => {
  const t = demoTasks.find((x) => x.name === m[1]) ?? fail(404, '没有这个任务')
  if (!t.can_run) fail(400, '这个任务不能手动运行')
  const began = Date.now()
  await sleep(between(400, 900))
  Object.assign(t, { last_at: began, last_ok_at: began, last_duration_ms: Date.now() - began, runs: t.runs + 1, streak: 0, last_error: undefined })
  return tasksView()
})

// demoRequest 应答一个管理端请求：口令不是 demo 时返回 401，和真实服务一样；其它错误返回 { error }。
// 稍等一小会儿再返回，加载状态和真实环境看起来一致。
export async function demoRequest(method: string, path: string, body: unknown, password: string): Promise<DemoResponse> {
  await sleep(between(60, 180))
  if (password !== DEMO_PASSWORD) return { status: 401, data: { error: 'invalid admin password' } }
  const url = new URL(path, 'http://demo.local')
  const sub = url.pathname.replace(/^\/api\/admin/, '')
  for (const [m, re, handler] of routes) {
    if (m !== method) continue
    const match = sub.match(re)
    if (!match) continue
    try {
      return { status: 200, data: structuredClone(await handler(match, url.searchParams, (body ?? {}) as Body)) }
    } catch (e) {
      if (e instanceof DemoError) return { status: e.status, data: { error: e.message } }
      throw e
    }
  }
  return { status: 404, data: { error: `演示站没有模拟这个接口：${method} ${url.pathname}` } }
}
