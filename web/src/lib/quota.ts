// 额度：上游的额度统一成额度窗口（名称、适用的模型、剩余比例、重置时间）。账号页的额度条、详情共用。
import type { Account, PaidCredits, QuotaWindow } from '@/api/client'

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

// forecastable 判断账号能不能做容量预测：有账号级（不分模型）、至少 7 天、知道重置时间的额度窗口（同服务端）。
export function forecastable(windows: QuotaWindow[] | null | undefined): boolean {
  return !!windows?.some((w) => !w.models?.length && (w.period_ms ?? 0) >= 7 * 86400_000 && !!w.reset_at)
}

// tightest 返回剩余最少的窗口（号池按适用窗口里最紧的避让），没有窗口时为 null。
export function tightest(windows: QuotaWindow[] | null | undefined): QuotaWindow | null {
  if (!windows?.length) return null
  return windows.reduce((a, w) => (w.remaining < a.remaining ? w : a))
}

// planExhausted 返回用完了、还没到重置的账号级窗口（不分模型的，即套餐额度），有几个时取重置最晚的（不知道重置时间的
// 算最晚），没有时为 null（同服务端，号池到重置为止不派，开了点数续用、点数能用时扣点数接着用）。
export function planExhausted(windows: QuotaWindow[] | null | undefined, now = Date.now()): QuotaWindow | null {
  let out: QuotaWindow | null = null
  for (const w of windows ?? []) {
    if (w.models?.length || w.remaining > 0 || (w.reset_at && w.reset_at <= now)) continue
    if (!out || !w.reset_at || (out.reset_at && w.reset_at > out.reset_at)) out = w
  }
  return out
}

// creditsBadge 是付费点数的徽章：能用时绿色写余额（不限量写不限量），用不了时灰色。余额是上游的十进制文本，最多显示
// 两位小数。
export function creditsBadge(c: PaidCredits | null | undefined): { text: string; tone: 'success' | 'muted' } {
  const n = Number(c?.balance)
  const balance = c?.balance && Number.isFinite(n) ? n.toLocaleString('zh-CN', { maximumFractionDigits: 2 }) : (c?.balance ?? '')
  if (c?.usable) {
    if (c.unlimited) return { text: '不限量', tone: 'success' }
    return { text: balance ? `余额 ${balance}` : '点数可用', tone: 'success' }
  }
  return { text: c && (c.unlimited || n > 0) ? '点数暂不能用' : '没有可用点数', tone: 'muted' }
}

// isLow 判断剩余比例是否低于避让阈值（百分比，0 为不避让）。
export function isLow(remaining: number, lowQuota: number): boolean {
  return lowQuota > 0 && remaining * 100 < lowQuota
}

// quotaStale 判断账号的额度数据是否可能已过期：停用的账号不再刷新；启用的超过两个刷新间隔（再加 5 分钟余量）没刷新，
// 关了后台刷新时超过一天。
export function quotaStale(account: Account, quotaRefresh: number): boolean {
  const at = account.quota_refreshed_at
  if (!at) return false
  if (account.status !== 'enabled') return true
  const limit = quotaRefresh > 0 ? quotaRefresh * 2000 + 5 * 60_000 : 24 * 3600_000
  return Date.now() - at > limit
}
