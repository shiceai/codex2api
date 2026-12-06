// 用量口径（设置 → 价格）里管理端显示用的两项，每次打开管理端取一次，设置页保存后更新：
//   - 下游计费倍率：设了时，费用算式（用量页悬停、调用详情）和概览另外显示下游计费 = 官方价费用 × 倍率，给管理员和
//     credit、官方价费用对比成本；0 表示没设，不显示。
//   - credit 单价（美元/credit）：显示 credit 的地方悬停给出折合的美元金额；0 表示不折合。
import { ref } from 'vue'
import { api, type Metering, type MeteringView, type UsageRecord } from '@/api/client'
import { fmtCost } from '@/lib/cost'

const rate = ref(0)
const creditPrice = ref(0)
let loading: Promise<void> | null = null

function load() {
  loading ??= api
    .get<MeteringView>('/api/admin/settings/metering')
    .then((v) => setMetering(v.settings))
    .catch(() => {
      loading = null // 下次再取
    })
}

// useDownstreamRate 返回下游计费倍率（0 表示没设），第一次调用时从服务端取。
export function useDownstreamRate() {
  load()
  return rate
}

// useCreditPrice 返回 credit 单价（美元，0 表示不折合），第一次调用时从服务端取。
export function useCreditPrice() {
  load()
  return creditPrice
}

// setMetering 在设置页读到或保存设置后更新。
export function setMetering(s: Metering) {
  rate.value = s.downstream_rate
  creditPrice.value = s.credit_price
}

// downstreamCost 是下游计费（十亿分之一美元）：官方价费用 × 倍率；没设倍率或没算费用时为 null。
export function downstreamCost(nanos: number | null | undefined, r: number): number | null {
  return r > 0 && nanos != null ? Math.round(nanos * r) : null
}

// AlignGap 是按 credit 对齐没对齐上的差距：nanos 是按对齐倍率的费用减 credit 折算（十亿分之一美元，负数是少算），
// reason 是原因；老记录没存对齐倍率和单价时两项都为空。
export interface AlignGap {
  nanos: number | null
  reason: string
}

// Kiro 按输出扣的 credit 约是同样多新输入的 18 倍（官方价是 5 倍；2026-12-04 按 Opus 5.5、Sonnet 4.6 的实测），
// 输出折成这个分量后不少于全部输入（含扣掉的系统提示）时，credit 主要花在输出上。
const kiroOutputWeight = 18

// alignGap 返回调到极限仍没对齐的记录的差距，对齐上了或没对齐过时为 null。少算时按 credit 主要花在哪推断原因：
// 输出；输入不超过扣掉的 Kiro 系统提示时是系统提示；否则是这轮新增的内容多。多算（全记成读取仍偏高）很少见。
export function alignGap(r: UsageRecord): AlignGap | null {
  const c = r.detail?.cache
  if (!c?.aligned || !c.capped) return null
  if (!c.align_rate || !c.credit_price || r.cost_nanos == null || r.credits == null) return { nanos: null, reason: '' }
  const nanos = Math.round(r.cost_nanos * c.align_rate - r.credits * c.credit_price * 1e9)
  const sys = r.detail?.system_tokens ?? 0
  let reason = 'credit 很少，全记成缓存读取仍高于 credit 折算'
  if (nanos < 0) {
    if (r.output_tokens * kiroOutputWeight >= r.prompt_tokens + sys) {
      reason = '输出多，Kiro 按输出扣的 credit 多，全记成缓存写入也不够'
    } else if (r.prompt_tokens <= sys) {
      reason = '输入太少，credit 主要花在 Kiro 自带的系统提示上'
    } else {
      reason = '这轮新增的内容远多于已缓存的部分，全记成缓存写入也不够'
    }
  }
  return { nanos, reason }
}

// fmtMultiplier 是倍率的写法，如 0.2 倍。
export const fmtMultiplier = (r: number) => `${r} 倍`

// creditTip 是 credit 的悬停说明，如"$0.02/credit，折合 $0.00026"；没有 credit 或不折合时为空。
export function creditTip(credits: number | null | undefined, price: number): string {
  if (credits == null || !(price > 0)) return ''
  return `$${price}/credit，折合 ${fmtCost(Math.round(credits * price * 1e9))}`
}
