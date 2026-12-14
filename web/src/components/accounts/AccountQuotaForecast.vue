<script lang="ts">
// reports 是各账号上次查到的预测：弹窗再打开时先显示它，同时在后台再查。
const reports = new Map<number, QuotaForecast[]>()
</script>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, type Account, type QuotaForecast, type QuotaForecastSource } from '@/api/client'
import { fmtTokens } from '@/lib/utils'
import { fmtCost } from '@/lib/cost'
import { Skeleton } from '@/components/ui/skeleton'
import DotBadge from '@/components/DotBadge.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 额度弹窗里的容量预测：按本周期的额度读数和经过网关的用量，估账号一整个周期（每周、每月）大概能跑多少 Token、
// 值多少费用（见 relay.QuotaForecast）。打开、换账号、额度刷新后查一次；内容区最少三行高（一行已用、两行预测），
// 加载中、没法预测时弹窗高度不变（弹窗居中，高度一变整个弹窗会跳）。
const props = defineProps<{ account: Account }>()

const forecasts = ref<QuotaForecast[] | null>(null)
const error = ref('')

async function load(id: number) {
  try {
    const res = await api.get<{ forecasts: QuotaForecast[] }>(`/api/admin/accounts/${id}/quota-forecast`)
    reports.set(id, res.forecasts)
    if (props.account.id === id) {
      forecasts.value = res.forecasts
      error.value = ''
    }
  } catch (e) {
    if (props.account.id === id && !forecasts.value) error.value = (e as Error).message
  }
}

watch(
  () => [props.account.id, props.account.quota_refreshed_at] as const,
  ([id], old) => {
    if (old?.[0] !== id) {
      forecasts.value = reports.get(id) ?? null
      error.value = ''
    }
    void load(id)
  },
  { immediate: true },
)

const periodName: Record<QuotaForecast['period'], string> = { week: '每周', month: '每月' }

// sources 是依据的窗口（去重），每个一行写已用多少、网关记下多少。
const sources = computed(() => {
  const m = new Map<number, QuotaForecastSource>()
  for (const f of forecasts.value ?? []) if (f.source) m.set(f.source.period_ms, f.source)
  return [...m.values()]
})
// sharedReason：每个周期都没法预测、原因相同时只写一行。
const sharedReason = computed(() => {
  const fs = forecasts.value ?? []
  const r = fs[0]?.reason
  return r && fs.every((f) => f.reason === r) ? r : ''
})
const preliminary = computed(() => forecasts.value?.some((f) => !f.reason && f.preliminary) ?? false)

// 已用比例和额度窗口列表的"剩余"对得上：剩余向下取整，已用是 100 减它。
function usedText(s: QuotaForecastSource): string {
  const used = 100 - Math.floor((1 - s.used) * 100 + 1e-9)
  const cost = s.cost_nanos != null ? `、${fmtCost(s.cost_nanos)}` : ''
  return `${s.name}已用 ${used}%，网关记录 ${fmtTokens(s.tokens)} Token${cost}`
}

// fmtEstimate 是预计费用的写法：100 美元以上不要小数。
function fmtEstimate(nanos: number): string {
  const usd = nanos / 1e9
  return usd >= 100 ? '$' + Math.round(usd).toLocaleString('en-US') : fmtCost(nanos)
}
</script>

<template>
  <section class="space-y-2">
    <div class="flex items-center gap-2">
      <h3 class="inline-flex items-center gap-0.5 text-sm font-semibold">
        容量预测
        <InfoPopover label="容量预测">
          <p>按本周期的额度读数和经过网关的用量，估账号一整个周期大概能跑多少 Token、值多少费用。</p>
          <p>只算经过网关的请求，模型组合、缓存命中率变了会有偏差；费用按 OpenAI 官方 API 价折算，不是订阅价。</p>
          <p>额度至少用掉 5% 才预测，不到 10% 时标"初步"。只供参考，不参与调度和计费。</p>
        </InfoPopover>
      </h3>
      <DotBadge v-if="preliminary" tone="warning">初步</DotBadge>
    </div>
    <div class="rounded-lg border px-4 py-3 text-sm">
      <div class="min-h-17 space-y-1">
        <p v-if="error" class="text-destructive">{{ error }}</p>
        <template v-else-if="forecasts">
          <p v-for="s in sources" :key="s.period_ms" class="text-muted-foreground tabular-nums">{{ usedText(s) }}</p>
          <p v-if="sharedReason" class="text-muted-foreground">{{ sharedReason }}</p>
          <template v-else>
            <div v-for="f in forecasts" :key="f.period" class="flex flex-wrap items-center gap-x-3 tabular-nums">
              <span class="w-8 shrink-0 text-muted-foreground">{{ periodName[f.period] }}</span>
              <span v-if="f.reason" class="text-muted-foreground">{{ f.reason }}</span>
              <template v-else>
                <span class="w-28 shrink-0">≈ {{ fmtTokens(f.tokens) }} Token</span>
                <span
                  v-if="f.cost_nanos != null"
                  :class="f.cost_incomplete && 'text-amber-600 dark:text-amber-400'"
                  :title="f.cost_incomplete ? '有用量没算出费用，费用偏低' : undefined"
                  >≈ {{ fmtEstimate(f.cost_nanos) }}</span
                >
                <span v-if="f.extrapolated" class="ml-auto text-xs text-muted-foreground">按{{ f.source?.name }}折算</span>
              </template>
            </div>
          </template>
        </template>
        <!-- 还没查到：三行占位，行高同上 -->
        <template v-else>
          <div class="flex h-5 items-center"><Skeleton class="h-3.5 w-56" /></div>
          <div class="flex h-5 items-center"><Skeleton class="h-3.5 w-44" /></div>
          <div class="flex h-5 items-center"><Skeleton class="h-3.5 w-44" /></div>
        </template>
      </div>
    </div>
  </section>
</template>
