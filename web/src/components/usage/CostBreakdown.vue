<script setup lang="ts">
import { computed } from 'vue'
import type { UsageRecord } from '@/api/client'
import { cacheRates, fmtCost, fmtRate } from '@/lib/cost'
import { alignGap, downstreamCost, fmtMultiplier, useCreditPrice, useDownstreamRate } from '@/lib/metering'
import { fmtCreditUsage } from '@/lib/quota'
import { fmtNum } from '@/lib/utils'
import { Badge } from '@/components/ui/badge'

// 一条用量的费用算法：按哪个价格（型号、官方或手动），各部分 token × 单价，联网搜索的次数 × 搜索单价（附加费用），合计；设了下游倍率时再加一行下游计费，
// 对齐过的记录加一行按对齐倍率的费用；最后是这条记录的 credit 和折合的美元，几种成本放在一起对比；调到极限仍没对齐的，
// 再用琥珀色标出差额和原因。费用悬浮和详情弹窗共用。
// 没算费用时说明原因：没有 token（失败的请求），或记录时还没有这个模型的价格（有了价格后会补算）。
const props = defineProps<{ record: UsageRecord }>()

const cost = computed(() => props.record.detail?.cost)
const rate = useDownstreamRate()
// 对齐过的记录按当时的对齐倍率算一遍，应等于 credit 折算。
const alignRate = computed(() => (props.record.detail?.cache?.aligned ? (props.record.detail.cache.align_rate ?? 0) : 0))
const gap = computed(() => alignGap(props.record))
const rows = computed(() => {
  const r = props.record
  const c = cost.value
  if (!c) return []
  const cached = Math.min(r.cached_tokens ?? 0, r.prompt_tokens)
  const written = Math.min(r.cache_write_tokens ?? 0, r.prompt_tokens - cached)
  const written1h = Math.min(r.detail?.cache?.write_1h ?? 0, written)
  const rates = cacheRates(c)
  const thoughts = r.thoughts_tokens ?? 0
  const out = [{ label: '普通输入', tokens: r.prompt_tokens - cached - written, rate: c.input }]
  if (cached > 0) out.push({ label: '缓存读取', tokens: cached, rate: c.cache_read })
  if (written > written1h) out.push({ label: '缓存写入', tokens: written - written1h, rate: rates.write })
  if (written1h > 0) out.push({ label: '1 小时写入', tokens: written1h, rate: rates.write1h })
  out.push({ label: thoughts > 0 ? '输出 + 推理' : '输出', tokens: r.output_tokens + thoughts, rate: c.output })
  // token × 百万分之一美元每百万 token ÷ 1000 = 十亿分之一美元
  return out.map((x) => ({ ...x, nanos: Math.round((x.tokens * x.rate) / 1000) }))
})
// 联网搜索费：按官方价每次另加，是附加费用（搜索不扣 credit，也不参与按 credit 对齐）。
const search = computed(() => {
  const c = cost.value
  if (!c?.web_searches || !c.web_search) return null
  return { label: `联网搜索 ${c.web_searches} 次 × ${fmtRate(c.web_search)}`, nanos: c.web_searches * c.web_search }
})
// credit 一行：对齐过的记录按对齐时的单价折算（和"按对齐倍率"那行对得上），其余按当前单价；没设单价时只给 credit 数。
const creditPrice = useCreditPrice()
const credit = computed(() => {
  const r = props.record
  if (r.credits == null) return null
  const price = (r.detail?.cache?.aligned && r.detail.cache.credit_price) || creditPrice.value
  return {
    label: price > 0 ? `Credit ${fmtCreditUsage(r.credits)} × $${price}` : `Credit ${fmtCreditUsage(r.credits)}`,
    value: price > 0 ? fmtCost(Math.round(r.credits * price * 1e9), true) : '',
  }
})
const reason = computed(() =>
  props.record.total_tokens > 0
    ? `记录时还没有 ${props.record.resolved_model || props.record.request_model} 的价格，在设置 → 价格里设置后会补算。`
    : '没有 Token，不计费用。',
)
</script>

<template>
  <div v-if="cost" class="space-y-2 text-xs">
    <div class="flex flex-wrap items-center gap-1.5">
      <span class="text-muted-foreground">按</span>
      <span>{{ cost.model }}</span>
      <span class="text-muted-foreground">{{ cost.source === 'manual' ? '手动价' : '官方价' }}</span>
      <Badge v-if="cost.promo" variant="outline" class="text-muted-foreground">限时价</Badge>
      <Badge v-if="cost.tier" variant="outline" class="text-muted-foreground">长提示价</Badge>
    </div>
    <dl class="space-y-1 tabular-nums">
      <div v-for="row in rows" :key="row.label" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">{{ row.label }} {{ fmtNum(row.tokens) }} × {{ fmtRate(row.rate) }}</dt>
        <dd>{{ fmtCost(row.nanos, true) }}</dd>
      </div>
      <div v-if="search" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">{{ search.label }}</dt>
        <dd>{{ fmtCost(search.nanos, true) }}</dd>
      </div>
      <div class="mt-1 flex justify-between gap-3 border-t pt-1.5 font-semibold">
        <dt>合计</dt>
        <dd>{{ fmtCost(cost.nanos, true) }}</dd>
      </div>
      <div v-if="rate > 0" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">下游计费（{{ fmtMultiplier(rate) }}）</dt>
        <dd>{{ fmtCost(downstreamCost(cost.nanos, rate), true) }}</dd>
      </div>
      <div v-if="alignRate" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">按对齐倍率（{{ fmtMultiplier(alignRate) }}）</dt>
        <dd>{{ fmtCost(downstreamCost(cost.nanos, alignRate), true) }}</dd>
      </div>
      <div v-if="credit" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">{{ credit.label }}</dt>
        <dd>{{ credit.value }}</dd>
      </div>
      <div v-if="gap && gap.nanos != null" class="flex justify-between gap-3 text-amber-600 dark:text-amber-400">
        <dt>比 credit 折算{{ gap.nanos < 0 ? '少' : '多' }}</dt>
        <dd>{{ fmtCost(Math.abs(gap.nanos), true) }}</dd>
      </div>
    </dl>
    <p v-if="gap" class="text-amber-600 dark:text-amber-400">没有完全对齐<template v-if="gap.reason">：{{ gap.reason }}</template>。</p>
    <p class="text-muted-foreground">
      单价为美元每百万 token<template v-if="search">，联网搜索为美元每千次，是附加费用，不参与按 credit 对齐</template
      ><template v-if="cost.backfilled">；记录时还没有价格，按当时有效的价格补算</template>。
    </p>
  </div>
  <div v-else class="space-y-2 text-xs">
    <p class="text-muted-foreground">{{ reason }}</p>
    <dl v-if="credit" class="flex justify-between gap-3 tabular-nums">
      <dt class="text-muted-foreground">{{ credit.label }}</dt>
      <dd>{{ credit.value }}</dd>
    </dl>
  </div>
</template>
