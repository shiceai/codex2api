<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import { Activity, CircleDollarSign, Coins, RefreshCw, Users } from '@lucide/vue'
import { api, errorMessage, type HourlyUsage, type Overview, type UsageSummary } from '@/api/client'
import { fmtDuration, fmtNum, fmtShortTime, fmtTokens, todayStart } from '@/lib/utils'
import { fmtTokRate } from '@/lib/usage'
import { useLive } from '@/lib/live'
import { useAutoRefresh } from '@/lib/refresh'
import { fmtCost } from '@/lib/cost'
import { downstreamCost, fmtMultiplier, useDownstreamRate } from '@/lib/metering'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import InfoPopover from '@/components/InfoPopover.vue'
import LoadError from '@/components/LoadError.vue'
import PageActions from '@/components/PageActions.vue'
import PoolPauseAlert from '@/components/PoolPauseAlert.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'
import OpsHealthAlert from '@/components/ops/OpsHealthAlert.vue'
import AccountsCard from '@/components/overview/AccountsCard.vue'
import HealthTimeline from '@/components/overview/HealthTimeline.vue'
import MetricCard, { type MetricCramped, type MetricDelta, type MetricDetail } from '@/components/overview/MetricCard.vue'
import ModelUsageCard from '@/components/overview/ModelUsageCard.vue'
import TrendChart, { type TrendMode } from '@/components/overview/TrendChart.vue'

// 概览：四张指标卡（账号、今日请求、今日 Token、今日费用，带较昨日同一时段的涨跌和总计；费用卡另有下游计费，
// 没设下游倍率时是平均每次请求的费用），今日每小时趋势和
// 模型用量，账号（号池状态和各账号用量），今日请求健康。都按浏览器本地的今天零点起算；"总"含已按保留期清理掉的记录。
const data = ref<Overview | null>(null)
const error = ref('')
// 实时并发：轮询 /api/admin/live，账号卡里的进行中请求数和号池暂停提示用它。离开页面自动停。
const live = useLive()

// 失败时保留上次的数据，顶部显示原因，下次成功后消失。
async function load(): Promise<boolean> {
  try {
    data.value = await api.get<Overview>(`/api/admin/overview?since=${todayStart()}`)
    error.value = ''
    return true
  } catch (e) {
    error.value = errorMessage(e)
    return false
  }
}
// 每 30 秒自动刷新（页面可见时），顶栏的按钮可随时手动刷新。
const { refreshing, updatedAt, refresh } = useAutoRefresh(load, 30_000)

const pad2 = (n: number) => String(n).padStart(2, '0')
// 较昨日：和昨天同一时段（零点到现在这个钟点）比；昨天同时段为 0 时不比。
function delta(cur: number, prev: number, show: (v: number) => string): MetricDelta | null {
  if (prev <= 0) return null
  const now = new Date()
  return { pct: (cur - prev) / prev, title: `昨天 00:00–${pad2(now.getHours())}:${pad2(now.getMinutes())}：${show(prev)}` }
}
const pct = (a: number, b: number) => (b ? `${Math.floor((a / b) * 1000) / 10}%` : '—')
const sinceText = (ms: number) => (ms ? `自 ${new Date(ms).toLocaleDateString()} 起，含已清理的记录` : '')

// 指标卡右上的小趋势线：今天已经过完的小时里最近 12 个。不含还没过完的当前小时：它的数天然偏少，
// 放在末尾像是突然下跌。
function recent(pick: (h: HourlyUsage) => number): number[] {
  const now = Date.now()
  return (data.value?.hourly ?? []).filter((h) => h.start + 3600_000 <= now).slice(-12).map(pick)
}

const empty: UsageSummary = {
  requests: 0,
  successes: 0,
  prompt_tokens: 0,
  output_tokens: 0,
  cached_tokens: 0,
  total_tokens: 0,
  cost_nanos: 0,
  unpriced: 0,
}
const downstreamRate = useDownstreamRate()
const cards = computed(() => {
  const d = data.value
  const today = d?.today ?? empty
  const yday = d?.yesterday ?? empty
  const totals = d?.totals ?? { ...empty, since: 0 }
  const p = d?.pool
  const usable = p ? p.available + p.warming + p.cooling : 0
  const unusable = p ? p.paused + p.disabled : 0
  const since = sinceText(totals.since)
  const rate = downstreamRate.value
  const costNote = today.unpriced ? `按官方价估算，不扣费；${fmtNum(today.unpriced)} 次请求的模型没有价格，没算进去` : '按官方价估算，不扣费'
  return [
    {
      title: '账号',
      icon: Users,
      tone: 'blue' as const,
      ring: { part: usable, total: p?.total ?? 0 },
      value: fmtNum(p?.total ?? 0),
      details: [
        { label: '可用', value: fmtNum(usable), tone: 'good', title: '能接请求的账号，含预热中和有模型在冷却的' },
        { label: '不可用', value: fmtNum(unusable), tone: unusable ? 'bad' : undefined, title: '暂停和停用的账号' },
      ] as [MetricDetail, MetricDetail],
    },
    {
      title: '今日请求',
      icon: Activity,
      tone: 'blue' as const,
      spark: recent((h) => h.requests),
      value: fmtNum(today.requests),
      delta: delta(today.requests, yday.requests, fmtNum),
      details: [
        { label: '总请求', value: fmtNum(totals.requests), title: since },
        { label: '成功率', value: pct(today.successes, today.requests), title: '今日 2xx 请求的比例' },
      ] as [MetricDetail, MetricDetail],
    },
    {
      title: '今日 Token',
      icon: Coins,
      tone: 'green' as const,
      spark: recent((h) => h.total_tokens),
      value: fmtTokens(today.total_tokens),
      delta: delta(today.total_tokens, yday.total_tokens, fmtTokens),
      details: [
        { label: '总 Token', value: fmtTokens(totals.total_tokens), title: since },
        { label: '缓存命中', value: pct(today.cached_tokens, today.prompt_tokens), title: '今日输入 Token 里命中缓存的比例' },
      ] as [MetricDetail, MetricDetail],
    },
    {
      title: '今日费用',
      icon: CircleDollarSign,
      tone: 'amber' as const,
      spark: recent((h) => h.cost_nanos),
      value: fmtCost(today.cost_nanos),
      valueTitle: costNote,
      delta: delta(today.cost_nanos, yday.cost_nanos, (v) => fmtCost(v)),
      details: [
        { label: '总费用', value: fmtCost(totals.cost_nanos), title: since },
        rate > 0
          ? { label: '下游计费', value: fmtCost(downstreamCost(today.cost_nanos, rate)), title: `今日费用 × ${fmtMultiplier(rate)}（设置 → 价格）` }
          : {
              label: '每次请求',
              value: fmtCost(today.successes ? Math.round(today.cost_nanos / today.successes) : null),
              title: '今日平均每次成功请求的费用',
            },
      ] as [MetricDetail, MetricDetail],
    },
  ]
})

// 指标卡的排法四张一起变，看起来对称（各卡哪里放不下按卡片名记）：有一张底部两格左右排放不下，四张都改成上下排；
// 有一张主数字和涨跌胶囊一行放不下，四张的胶囊都放到数字下面一行。
const cramped = reactive<Record<string, MetricCramped>>({})
const stackDetails = computed(() => Object.values(cramped).some((c) => c.details))
const deltaBelow = computed(() => Object.values(cramped).some((c) => c.delta))

const trendModes: { value: TrendMode; label: string }[] = [
  { value: 'requests', label: '请求' },
  { value: 'tokens', label: 'Token' },
  { value: 'latency', label: '耗时' },
]
const trendMode = ref<TrendMode>('requests')

// 今日可用率：成功 /（成功 + 上游错误 + 本地错误），调用方原因的失败不算。
const availability = computed(() => {
  let ok = 0
  let valid = 0
  for (const b of data.value?.health ?? []) {
    ok += b.success
    valid += b.success + b.upstream + b.local
  }
  return valid ? pct(ok, valid) : '—'
})
const firstTokenAvg = computed(() => {
  const v = data.value?.first_token_avg
  return v == null ? '—' : fmtDuration(v)
})
const rateAvg = computed(() => {
  const v = data.value?.rate_avg
  return v == null ? '—' : fmtTokRate(v)
})
</script>

<template>
  <div class="space-y-6">
    <!-- 顶栏：更新时间（窄屏收起）和刷新。不加 aria-live：每 30 秒自动刷新，读屏会被反复打断 -->
    <PageActions>
      <span v-if="updatedAt" class="hidden text-xs text-muted-foreground tabular-nums @md/main:inline">
        更新于 {{ fmtShortTime(updatedAt) }}
      </span>
      <Tooltip>
        <TooltipTrigger as-child>
          <Button variant="outline" size="icon-sm" aria-label="刷新" :aria-busy="refreshing" @click="refresh">
            <RefreshCw :class="refreshing && 'animate-spin'" />
          </Button>
        </TooltipTrigger>
        <TooltipContent>刷新，每 30 秒自动刷新</TooltipContent>
      </Tooltip>
    </PageActions>

    <LoadError v-if="error" :message="error" />
    <PoolPauseAlert v-if="live.poolPause.value" :pause="live.poolPause.value" @resumed="live.refresh()" />
    <OpsHealthAlert />

    <!-- 四张指标卡：窄时两列两行，够宽时一行 -->
    <div class="grid grid-cols-2 gap-3 sm:gap-4 @5xl/main:grid-cols-4">
      <MetricCard
        v-for="c in cards"
        :key="c.title"
        v-bind="c"
        :stacked="stackDetails"
        :delta-below="deltaBelow"
        @cramped="(v) => (cramped[c.title] = v)"
      />
    </div>

    <!-- 趋势和模型用量：够宽时左宽右窄并排 -->
    <div class="grid gap-6 @5xl/main:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
      <Card class="min-w-0">
        <CardHeader>
          <CardTitle class="flex items-center gap-1">
            今日趋势
            <InfoPopover label="今日趋势">
              <p>今天每小时一根柱子（耗时是每小时一个点），悬停或点按看这一小时的明细。</p>
              <p>Token：缓存读取是输入里命中缓存的部分，推理是模型思考用的 Token。</p>
              <p>耗时只算成功的请求；首字是上游开始响应的时间，不含模型思考。</p>
            </InfoPopover>
          </CardTitle>
          <CardAction><SegmentedControl v-model="trendMode" :options="trendModes" label="指标" hide-label /></CardAction>
        </CardHeader>
        <!-- 图表填满卡片：和旁边的模型用量等高时不在下面留空 -->
        <CardContent class="flex flex-1 flex-col">
          <TrendChart :buckets="data?.hourly ?? []" :mode="trendMode" />
        </CardContent>
      </Card>
      <ModelUsageCard :models="data?.usage_by_model ?? []" />
    </div>

    <AccountsCard
      v-if="data"
      :pool="data.pool"
      :accounts="data.by_account"
      :live-in-flight="live.loaded.value ? live.inFlight.value : null"
      :live-total="live.loaded.value ? live.total.value : null"
    />

    <Card>
      <CardHeader>
        <CardTitle class="flex items-center gap-1">
          请求健康
          <InfoPopover label="请求健康">
            <p>今天每 15 分钟一格，按这一格的可用率着色：99% 以上正常，90% 以上有失败，更低是失败较多。</p>
            <p>可用率 = 成功 /（成功 + 上游错误 + 本地错误）。调用方自己造成的失败不算：请求本身有错、客户端断开、被 Key 的额度或允许的模型拦下等。</p>
            <p>平均首字：今天成功请求从网关收到到上游开始响应的平均时间，含排队和换号重试，不含模型思考。明显变长说明账号或链路不稳。</p>
            <p>平均速率：上游开始响应后每秒输出的 Token（含推理），按 Token 加权；输出太短（不足 20 个 Token）和生图不算。各模型速度差别大，按模型看"今日模型用量"。</p>
          </InfoPopover>
        </CardTitle>
        <!-- 窄的时候三项放不下，折到标题下面一行、靠左 -->
        <CardAction
          class="flex gap-5 text-right @max-sm/card-header:col-span-2 @max-sm/card-header:col-start-1 @max-sm/card-header:row-span-1 @max-sm/card-header:row-start-2 @max-sm/card-header:mt-2 @max-sm/card-header:justify-self-start @max-sm/card-header:text-left"
        >
          <div>
            <div class="text-xs text-muted-foreground">可用率</div>
            <div class="text-lg leading-tight font-semibold tabular-nums">{{ availability }}</div>
          </div>
          <div>
            <div class="text-xs whitespace-nowrap text-muted-foreground">平均首字</div>
            <div class="text-lg leading-tight font-semibold whitespace-nowrap tabular-nums">{{ firstTokenAvg }}</div>
          </div>
          <div>
            <div class="text-xs whitespace-nowrap text-muted-foreground">平均速率</div>
            <div class="text-lg leading-tight font-semibold whitespace-nowrap tabular-nums">{{ rateAvg }}</div>
          </div>
        </CardAction>
      </CardHeader>
      <CardContent>
        <HealthTimeline :buckets="data?.health ?? []" />
      </CardContent>
    </Card>
  </div>
</template>
