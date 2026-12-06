// 额度：Kiro 的额度按账号算（credit），不分模型。账号页的额度条、详情共用。
import type { Account, Credits } from '@/api/client'

export type Severity = 'ok' | 'warning' | 'critical'
export function severity(remaining: number): Severity {
  if (remaining < 0.2) return 'critical'
  if (remaining < 0.5) return 'warning'
  return 'ok'
}
export const severityColor: Record<Severity, string> = {
  ok: 'var(--status-good)',
  warning: 'var(--chart-warning)',
  critical: 'var(--chart-failure)',
}

// 剩余比例的百分比写法：向下取整，避免没用完显示 100%；不到 1% 但没用完显示 <1%。
export function fmtPercent(remaining: number): string {
  if (remaining > 0 && remaining < 0.01) return '<1%'
  return `${Math.floor(remaining * 100)}%`
}

// creditsLeft 返回剩余 credit 的比例（0～1），没有额度数据或总量为 0 时为 null。
export function creditsLeft(c: Credits | null | undefined): number | null {
  if (!c || c.limit <= 0) return null
  return Math.max(c.limit - c.used, 0) / c.limit
}

// fmtCredits 是 credit 的写法：最多两位小数，去掉多余的 0。
export function fmtCredits(n: number): string {
  return n.toLocaleString(undefined, { maximumFractionDigits: 2 })
}

// fmtCreditUsage 是用量里 credit 消耗的写法：1 以上最多两位小数；不到 1 保留三位有效数字（如 0.00025、0.187）；
// 上游没报为 —。
export function fmtCreditUsage(n: number | null | undefined): string {
  if (n == null) return '—'
  if (n === 0) return '0'
  if (n >= 1) return n.toLocaleString(undefined, { maximumFractionDigits: 2 })
  if (n < 0.00001) return '<0.00001'
  return String(Number(n.toPrecision(3)))
}

// quotaStale 判断账号的额度数据是否可能已过期：停用的账号不再刷新；启用的超过两个刷新间隔（再加 5 分钟余量）没刷新，
// 关了后台刷新时超过一天。
export function quotaStale(account: Account, quotaRefresh: number): boolean {
  const at = account.subscription?.checked_at
  if (!at) return false
  if (account.status !== 'enabled') return true
  const limit = quotaRefresh > 0 ? quotaRefresh * 2000 + 5 * 60_000 : 24 * 3600_000
  return Date.now() - at > limit
}
