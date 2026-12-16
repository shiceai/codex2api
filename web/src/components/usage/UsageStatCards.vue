<script setup lang="ts">
import { computed, reactive } from 'vue'
import { Activity, CircleDollarSign, Coins } from '@lucide/vue'
import type { UsageSummary, UsageTotals } from '@/api/client'
import { fmtCost } from '@/lib/cost'
import { downstreamCost, fmtMultiplier, useDownstreamRate } from '@/lib/metering'
import { fmtNum, fmtTokens } from '@/lib/utils'
import MetricCard, { type MetricCramped, type MetricDetail } from '@/components/overview/MetricCard.vue'

// 用量页的统计卡片：请求（成功、失败各多少，成功率在悬停里）、Token、费用三张，大数字是当前时间范围和筛选条件下的合计
// （和下面的记录对得上），底部右格是 API Key 全部用量的累计（不含管理端的检测，含已按保留期清理掉的，不随筛选变化，和概览的"总请求"等同一口径）。
// 还没加载到时数字显示"—"。
const props = defineProps<{ summary: UsageSummary | null; totals: UsageTotals | null }>()

const downstreamRate = useDownstreamRate()

const pct = (a: number, b: number) => (b ? `${Math.floor((a / b) * 1000) / 10}%` : '—')
const dash = '—'

const cards = computed(() => {
  const s = props.summary
  const t = props.totals
  const totalTip = t?.since ? `API Key 的全部用量，自 ${new Date(t.since).toLocaleDateString()} 起，含已清理的记录，不随筛选变化` : 'API Key 的全部用量，不随筛选变化'
  const total = (show: (u: UsageSummary) => string, label: string): MetricDetail => ({ label, value: t ? show(t) : dash, title: totalTip })
  const rate = downstreamRate.value
  const costNote = s?.unpriced ? `按官方价估算，不扣费；${fmtNum(s.unpriced)} 次请求的模型没有价格，没算进去` : '按官方价估算，不扣费'
  return [
    {
      title: '请求',
      icon: Activity,
      tone: 'blue' as const,
      value: s ? fmtNum(s.requests) : dash,
      details: [
        s
          ? {
              label: '成功 / 失败',
              value: `${fmtNum(s.successes)} / ${fmtNum(s.requests - s.successes)}`,
              parts: [
                { text: fmtNum(s.successes), tone: s.successes > 0 ? 'good' : undefined },
                { text: fmtNum(s.requests - s.successes), tone: s.requests > s.successes ? 'bad' : undefined },
              ],
              title: `成功率 ${pct(s.successes, s.requests)}；失败是非 2xx 的请求，含客户端断开、请求本身有错`,
            }
          : { label: '成功 / 失败', value: dash },
        total((u) => fmtNum(u.requests), '总请求'),
      ] as [MetricDetail, MetricDetail],
    },
    {
      title: 'Token',
      icon: Coins,
      tone: 'green' as const,
      value: s ? fmtTokens(s.total_tokens) : dash,
      valueTitle: s ? `输入 ${fmtNum(s.prompt_tokens)}，输出 ${fmtNum(s.output_tokens)}` : undefined,
      details: [
        { label: '缓存命中', value: s ? pct(s.cached_tokens, s.prompt_tokens) : dash, title: '输入 Token 里命中缓存的比例' },
        total((u) => fmtTokens(u.total_tokens), '总 Token'),
      ] as [MetricDetail, MetricDetail],
    },
    {
      title: '费用',
      icon: CircleDollarSign,
      tone: 'amber' as const,
      value: s ? fmtCost(s.cost_nanos) : dash,
      valueTitle: costNote,
      details: [
        rate > 0
          ? { label: '下游计费', value: s ? fmtCost(downstreamCost(s.cost_nanos, rate)) : dash, title: `费用 × ${fmtMultiplier(rate)}（设置 → 价格）` }
          : { label: '平均每次', value: s && s.requests ? fmtCost(Math.round(s.cost_nanos / s.requests)) : dash, title: '费用 ÷ 请求数' },
        {
          ...total((u) => fmtCost(u.cost_nanos), '总费用'),
          // 下游计费合计按当前倍率乘全部费用，中途改过倍率时和当时实际计的有出入。
          ...(rate > 0 && t
            ? { title: `${totalTip}\n下游计费合计 ${fmtCost(downstreamCost(t.cost_nanos, rate))}（总费用 × ${fmtMultiplier(rate)}，按当前倍率）` }
            : {}),
        },
      ] as [MetricDetail, MetricDetail],
    },
  ]
})

// 同概览：有一张卡底部两格左右排放不下，三张都改成上下排。
const cramped = reactive<Record<string, MetricCramped>>({})
const stackDetails = computed(() => Object.values(cramped).some((c) => c.details))
</script>

<template>
  <!-- 窄时两列（费用卡占一整行），够宽时一行三张 -->
  <div class="grid grid-cols-2 gap-3 sm:gap-4 @3xl/main:grid-cols-3">
    <MetricCard
      v-for="(c, i) in cards"
      :key="c.title"
      v-bind="c"
      :class="i === cards.length - 1 && 'col-span-2 @3xl/main:col-span-1'"
      :stacked="stackDetails"
      @cramped="(v) => (cramped[c.title] = v)"
    />
  </div>
</template>
