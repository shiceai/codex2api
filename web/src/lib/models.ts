// 模型目录：账号页的模型数、模型筛选、冷却列表共用。Kiro 的目录里每个模型就是一个能请求的模型，不分档位。
import type { Account, Cooldown, ModelInfo, PublicModel } from '@/api/client'

// ModelEntry 是一个模型：ids 是它对应的模型 ID（就是它自己），tiers 恒为空（保留字段）。
export interface ModelEntry {
  id: string
  name: string
  ids: string[]
  tiers: string[]
}

const byName = (a: { name: string; id: string }, b: { name: string; id: string }) =>
  a.name.localeCompare(b.name) || a.id.localeCompare(b.id)

// modelEntries 把目录换成按名称排好的模型列表。
export function modelEntries(models: ModelInfo[] | null | undefined): ModelEntry[] {
  return (models ?? []).map((m) => ({ id: m.id, name: m.name || m.id, ids: [m.id], tiers: [] })).sort(byName)
}

export const modelCount = (models: ModelInfo[] | null | undefined) => (models ?? []).length

// resolvable 报告账号的目录里有没有这个模型。
export function resolvable(models: ModelInfo[] | null | undefined, id: string): boolean {
  return (models ?? []).some((m) => m.id === id)
}

// CooldownEntry 是冷却列表里的一个模型：reasons 是冷却原因，until 是恢复时间，details 是冷却明细（悬停看）。
export interface CooldownEntry {
  id: string
  name: string
  tiers: string[]
  reasons: string[]
  until: number
  details: Cooldown[]
}

// cooldownGroups 列出账号生效中的冷却，按模型名称排；internal 是目录里已经没有的模型的冷却。
export function cooldownGroups(account: Pick<Account, 'models' | 'cooldowns'>): { listed: CooldownEntry[]; internal: Cooldown[] } {
  const now = Date.now()
  const active = (account.cooldowns ?? []).filter((c) => c.until > now)
  const names = new Map((account.models ?? []).map((m) => [m.id, m.name || m.id]))
  const listed: CooldownEntry[] = []
  const internal: Cooldown[] = []
  for (const c of active) {
    const name = names.get(c.model)
    if (name == null) {
      internal.push(c)
      continue
    }
    listed.push({ id: c.model, name, tiers: [], reasons: [c.reason], until: c.until, details: [c] })
  }
  listed.sort(byName)
  internal.sort((a, b) => a.model.localeCompare(b.model))
  return { listed, internal }
}

// ModelOption 是账号页"模型"筛选的一个选项：total 是能用它的账号数（筛出来的条数），enabled 是其中启用的。
export interface ModelOption {
  id: string
  label: string
  total: number
  enabled: number
}

// modelOptions 汇总所有账号（含停用的）目录里的模型，作为按模型筛选的选项，按名称排；重名的在后面带上 ID 区分。
export function modelOptions(accounts: Account[]): ModelOption[] {
  const entries = new Map<string, ModelEntry>()
  for (const a of accounts) {
    for (const e of modelEntries(a.models)) {
      if (!entries.has(e.id)) entries.set(e.id, e)
    }
  }
  const names = new Map<string, number>()
  for (const e of entries.values()) names.set(e.name, (names.get(e.name) ?? 0) + 1)
  return [...entries.values()].sort(byName).map((e) => {
    const users = accounts.filter((a) => resolvable(a.models, e.id))
    return {
      id: e.id,
      label: (names.get(e.name) ?? 0) > 1 ? `${e.name}（${e.id}）` : e.name,
      total: users.length,
      enabled: users.filter((a) => a.status === 'enabled').length,
    }
  })
}

// officialModelId 是 Claude 模型的官方写法，同服务端 kiro.OfficialModelID：Kiro 的 claude-opus-5.5 写成 claude-opus-5-5，
// 其它模型原样。
export const officialModelId = (id: string) => id.replace(/^(claude-[a-z]+-\d+)\.(\d+)$/, '$1-$2')

// 对外模型列表的隐藏规则，和服务端一样：每行一个完整模型名或带 * 的通配，# 开头是注释，不分大小写；
// 规则写对外的 id（Claude 是官方写法）或 Kiro 目录里的 ID 都能匹配。
const escapeRe = (x: string) => x.replace(/[.+?^${}()|[\]\\]/g, (c) => '\\' + c)
const globMatch = (pattern: string, s: string) => new RegExp('^' + pattern.split('*').map(escapeRe).join('.*') + '$').test(s)

// hiddenRules 把规则文本拆成小写的模式。
export function hiddenRules(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim().toLowerCase())
    .filter((l) => l && !l.startsWith('#'))
}

// publicModelNames 是规则能匹配的写法：对外的 id 和 Kiro 目录里的 ID（小写）。
export const publicModelNames = (m: PublicModel) =>
  [m.id, m.upstream_id].filter((x): x is string => !!x).map((x) => x.toLowerCase())

// hiddenBy 返回隐藏这个模型的第一条规则，没被隐藏时为空。
export const hiddenBy = (rules: string[], m: PublicModel) =>
  rules.find((p) => publicModelNames(m).some((n) => globMatch(p, n))) ?? ''
