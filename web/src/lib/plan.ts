// 账号套餐和档次的写法：账号页的套餐标签、并发设置、概览的账号区共用。
import type { Account, Tier, TierConcurrency } from '@/api/client'

// tierLabel 是按档次的设置（如默认并发上限）里账号所属的档次名称：认不出档次的按 Pro。
export function tierLabel(tier: Tier | undefined): string {
  return tier === 'free' ? 'Free' : tier === 'ultra' ? 'Ultra' : 'Pro'
}

// tierDefault 返回账号没单独设置时按套餐档次的默认并发上限，认不出档次的按 Pro（和后端 pool.TierConcurrency.For 一致）。
export function tierDefault(defaults: TierConcurrency, tier: Tier | undefined): number {
  return tier === 'free' ? defaults.free : tier === 'ultra' ? defaults.ultra : defaults.pro
}

const dayMs = 24 * 3600 * 1000

// planExpiry 是账号订阅到期的提示：付费套餐 7 天内到期是 warning（"订阅 N 天后到期"），到期 7 天内、套餐已降成 Free 是 danger
// （"订阅已过期"），其余不提示。到期后套餐还是付费的多半已自动续费，等上游给出新的到期时间（如令牌刷新后）；过期更久的
// 套餐标签已是 Free，不再标（Free 账号的令牌里也可能留着很早以前的订阅）。
export function planExpiry(
  a: Pick<Account, 'plan_expires_at' | 'tier'>,
  now = Date.now(),
): { tone: 'warning' | 'danger'; label: string } | null {
  const exp = a.plan_expires_at
  if (!exp) return null
  const left = exp - now
  if (left > 0) {
    if (left > 7 * dayMs || a.tier === 'free') return null
    const days = Math.floor(left / dayMs)
    return { tone: 'warning', label: days ? `订阅 ${days} 天后到期` : '订阅 1 天内到期' }
  }
  return a.tier === 'free' && -left <= 7 * dayMs ? { tone: 'danger', label: '订阅已过期' } : null
}

// accountLabel 是界面上对账号的称呼：邮箱，没有时用名称，再没有用凭据标识（和后端 pool.Label 一致）。
export function accountLabel(a: Pick<Account, 'id' | 'email' | 'name' | 'hint'>): string {
  return a.email || a.name || a.hint || `#${a.id}`
}
