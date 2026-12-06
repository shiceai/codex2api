// 账号套餐的显示名称：账号页的套餐标签、详情、概览的账号区共用。
import type { Account, Subscription, Tier, TierConcurrency } from '@/api/client'

// planShort 是套餐简称：订阅名去掉开头的 KIRO（KIRO PRO 写 Pro、KIRO PRO+ 写 Pro+、KIRO FREE 写 Free），
// 其余写原名，没有时为"—"。
export function planShort(title: string, _tier?: Tier): string {
  const t = title.trim().replace(/^kiro\s+/i, '')
  if (!t) return '—'
  return t
    .toLowerCase()
    .split(/\s+/)
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(' ')
}

// planName 是套餐全称（订阅名，如 KIRO PRO），没有时为"—"。
export function planName(s: Subscription): string {
  return s.title || '—'
}

// tierLabel 是按档次的设置（如默认并发上限）里账号所属的档次名称：认不出档次的按 Pro。
export function tierLabel(tier: Tier | undefined): string {
  return tier === 'free' ? 'Free' : tier === 'ultra' ? 'Pro+ 及以上' : 'Pro'
}

// tierDefault 返回账号没单独设置时按套餐档次的默认并发上限，认不出档次的按 Pro（和后端 pool.TierConcurrency.For 一致）。
export function tierDefault(defaults: TierConcurrency, tier: Tier | undefined): number {
  return tier === 'free' ? defaults.free : tier === 'ultra' ? defaults.ultra : defaults.pro
}

// accountLabel 是界面上对账号的称呼：邮箱，没有时用名称，再没有用打码的 Key（和后端 pool.Account.Label 一致）。
export function accountLabel(a: Pick<Account, 'email' | 'name' | 'key_mask'>): string {
  return a.email || a.name || a.key_mask || '—'
}
