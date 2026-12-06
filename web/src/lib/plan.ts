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

// accountLabel 是界面上对账号的称呼：邮箱，没有时用名称，再没有用凭据标识（和后端 pool.Label 一致）。
export function accountLabel(a: Pick<Account, 'id' | 'email' | 'name' | 'hint'>): string {
  return a.email || a.name || a.hint || `#${a.id}`
}
