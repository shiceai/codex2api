<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { Account, QuotaForecast, QuotaForecastSource } from '@/api/client'
import { fmtTokens } from '@/lib/utils'
import { fmtCost } from '@/lib/cost'
import { cachedForecast, loadForecast } from '@/lib/forecast'
import { Skeleton } from '@/components/ui/skeleton'
import DotBadge from '@/components/DotBadge.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 额度弹窗里额度窗口下面的容量预测（见 relay.QuotaForecast）：分隔线下几行"名称 – 值"，名称列和上面的窗口名对齐。
// 网关用量是本周期经过网关的用量；预计每周、每月是一整个周期大概能跑多少；没法预测时一行写原因。弹窗打开前已经取过
// （见 AccountQuotaDialog），这里先显示缓存，换账号、额度刷新后再查。
const props = defineProps<{ account: Account }>()

const forecasts = ref<QuotaForecast[] | null>(null)
const error = ref('')

watch(
  () => [props.account.id, props.account.quota_refreshed_at] as const,
  ([id], old) => {
    if (old?.[0] !== id) {
      forecasts.value = cachedForecast(id) ?? null
      error.value = ''
    }
    loadForecast(id).then(
      (res) => {
        if (props.account.id !== id) return
        forecasts.value = res
        error.value = ''
      },
      (e) => {
        if (props.account.id === id && !forecasts.value) error.value = (e as Error).message
      },
    )
  },
  { immediate: true },
)

const info = [
  '按本周期的额度读数和经过网关的用量，估一整个周期大概能跑多少 Token、值多少费用。',
  '只算经过网关的请求，模型组合、缓存命中率变了会有偏差；费用按 OpenAI 官方 API 价折算，不是订阅价。',
  '额度至少用掉 5% 才预测，不到 10% 时标"初步"。只供参考，不参与调度和计费。',
]
const periodName: Record<QuotaForecast['period'], string> = { week: '每周', month: '每月' }

// sources 是依据的窗口（去重），Codex 只有一个；不止一个时值前面写窗口名。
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

function usageText(s: QuotaForecastSource): string {
  const name = sources.value.length > 1 ? `${s.name}：` : ''
  const cost = s.cost_nanos != null ? ` · ${fmtCost(s.cost_nanos)}` : ''
  return `${name}${fmtTokens(s.tokens)} Token${cost}`
}

// fmtEstimate 是预计费用的写法：100 美元以上不要小数。
function fmtEstimate(nanos: number): string {
  const usd = nanos / 1e9
  return usd >= 100 ? '$' + Math.round(usd).toLocaleString('en-US') : fmtCost(nanos)
}

// scaledFrom 是折算的说明，窗口名是数字开头（如"30 天"）时前面空一格。
const scaledFrom = (name = '') => (/^\d/.test(name) ? `按 ${name}折算` : `按${name}折算`)
</script>

<template>
  <div class="space-y-1.5 border-t pt-2.5">
    <template v-if="forecasts">
      <div v-for="s in sources" :key="s.period_ms" class="flex items-center gap-3">
        <span class="w-16 shrink-0 text-muted-foreground">网关用量</span>
        <span class="min-w-0 tabular-nums">{{ usageText(s) }}</span>
      </div>
      <div v-if="sharedReason" class="flex items-start gap-3">
        <span class="w-16 shrink-0 text-muted-foreground">预计</span>
        <span class="min-w-0 text-muted-foreground">
          {{ sharedReason }}
          <span class="-my-1 inline-flex align-middle">
            <InfoPopover label="容量预测"><p v-for="t in info" :key="t">{{ t }}</p></InfoPopover>
          </span>
        </span>
      </div>
      <template v-else>
        <div v-for="(f, i) in forecasts" :key="f.period" class="flex flex-wrap items-center gap-x-3 gap-y-0.5">
          <span class="w-16 shrink-0 text-muted-foreground">预计{{ periodName[f.period] }}</span>
          <span v-if="f.reason" class="min-w-0 text-muted-foreground">{{ f.reason }}</span>
          <span v-else class="tabular-nums">
            ≈ {{ fmtTokens(f.tokens) }} Token
            <template v-if="f.cost_nanos != null">
              ·
              <span
                :class="f.cost_incomplete && 'text-amber-600 dark:text-amber-400'"
                :title="f.cost_incomplete ? '有用量没算出费用，费用偏低' : undefined"
              >
                {{ fmtEstimate(f.cost_nanos) }}
              </span>
            </template>
          </span>
          <DotBadge v-if="!f.reason && f.preliminary" tone="warning" class="-ml-1">初步</DotBadge>
          <span v-if="i === 0" class="-my-1 -ml-2 inline-flex">
            <InfoPopover label="容量预测"><p v-for="t in info" :key="t">{{ t }}</p></InfoPopover>
          </span>
          <span v-if="!f.reason && f.extrapolated" class="ml-auto text-xs text-muted-foreground">{{ scaledFrom(f.source?.name) }}</span>
        </div>
      </template>
    </template>
    <div v-else-if="error" class="flex items-start gap-3">
      <span class="w-16 shrink-0 text-muted-foreground">预计</span>
      <span class="min-w-0 text-destructive">{{ error }}</span>
    </div>
    <!-- 打开前没取到（超过等待时间）：两行占位 -->
    <template v-else>
      <div class="flex h-5 items-center gap-3">
        <span class="w-16 shrink-0 text-muted-foreground">网关用量</span>
        <Skeleton class="h-3.5 w-36" />
      </div>
      <div class="flex h-5 items-center gap-3">
        <span class="w-16 shrink-0 text-muted-foreground">预计</span>
        <Skeleton class="h-3.5 w-44" />
      </div>
    </template>
  </div>
</template>
