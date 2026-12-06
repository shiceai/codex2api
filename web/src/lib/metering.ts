// 用量口径（设置 → 价格）里的下游计费倍率，每次打开管理端取一次，设置页保存后更新：设了时，费用算式（用量页悬停、
// 调用详情）和概览另外显示下游计费 = 官方价费用 × 倍率，给管理员对比成本；0 表示没设，不显示。
import { ref } from 'vue'
import { api, type Metering, type MeteringView } from '@/api/client'

const rate = ref(0)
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

// setMetering 在设置页读到或保存设置后更新。
export function setMetering(s: Metering) {
  rate.value = s.downstream_rate
}

// downstreamCost 是下游计费（十亿分之一美元）：官方价费用 × 倍率；没设倍率或没算费用时为 null。
export function downstreamCost(nanos: number | null | undefined, r: number): number | null {
  return r > 0 && nanos != null ? Math.round(nanos * r) : null
}

// fmtMultiplier 是倍率的写法，如 0.2 倍。
export const fmtMultiplier = (r: number) => `${r} 倍`
