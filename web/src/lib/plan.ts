// 账号套餐的写法：账号页的套餐标签、并发设置、概览的账号区共用。
import type { Account, Concurrency } from '@/api/client'

// planDefault 返回账号没单独设置时按套餐的默认并发上限：套餐（tier）有单独的上限时用它，其余用其他套餐的（和后端
// pool.Concurrency.For 一致）。
export function planDefault(defaults: Concurrency, tier: string | undefined): number {
  return (tier && defaults.plans[tier]) || defaults.other
}

// followDefault 是账号跟随的默认并发上限的写法，如"跟随 Pro 100 默认"；套餐没有单独的上限时是"跟随其他套餐默认"。
export function followDefault(defaults: Concurrency, a: Pick<Account, 'plan' | 'tier'>): string {
  return a.tier && defaults.plans[a.tier] && a.plan ? `跟随 ${a.plan} 默认` : '跟随其他套餐默认'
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
