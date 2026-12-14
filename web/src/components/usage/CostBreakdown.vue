<script setup lang="ts">
import { computed } from 'vue'
import type { UsageRecord } from '@/api/client'
import { bandNames, cacheRates, fmtCost, fmtRate, tierLabel } from '@/lib/cost'
import { downstreamCost, fmtMultiplier, useDownstreamRate } from '@/lib/metering'
import { fmtNum } from '@/lib/utils'
import { Badge } from '@/components/ui/badge'

// 一条用量的费用算法：按哪个价格（型号、官方或手动、档位、长上下文），各部分 token × 单价、联网搜索次数 × 单价，
// 合计；设了下游倍率时再加一行下游计费。
// 费用悬浮和详情弹窗共用。
// 没算费用时说明原因：没有 token（失败的请求），或记录时还没有这个模型的价格（有了价格后会补算）。
const props = defineProps<{ record: UsageRecord }>()

const cost = computed(() => props.record.detail?.cost)
const rate = useDownstreamRate()
const rows = computed(() => {
  const r = props.record
  const c = cost.value
  if (!c) return []
  const cached = Math.min(r.cached_tokens ?? 0, r.prompt_tokens)
  const written = Math.min(r.cache_write_tokens ?? 0, r.prompt_tokens - cached)
  const long = Math.min(r.cache_write_long_tokens ?? 0, written)
  const rates = cacheRates(c)
  const thoughts = r.thoughts_tokens ?? 0
  // token × 百万分之一美元每百万 token ÷ 1000 = 十亿分之一美元
  const item = (label: string, tokens: number, rate: number) => ({
    label: `${label} ${fmtNum(tokens)} × ${fmtRate(rate)}`,
    nanos: Math.round((tokens * rate) / 1000),
  })
  if (c.image_input) {
    // 生图、改图：输入分文字和图片两种单价，读缓存的部分先算在文字上（和服务端一致），输出全是图片。
    const img = Math.min(r.image_tokens, r.prompt_tokens)
    const cachedText = Math.min(cached, r.prompt_tokens - img)
    const out = [item('文字输入', r.prompt_tokens - img - cachedText, c.input)]
    if (cachedText > 0) out.push(item('文字缓存读取', cachedText, c.cache_read))
    if (img - (cached - cachedText) > 0) out.push(item('图片输入', img - (cached - cachedText), c.image_input))
    if (cached - cachedText > 0) out.push(item('图片缓存读取', cached - cachedText, c.image_cache_read ?? c.image_input))
    out.push(item('图片输出', r.output_tokens + thoughts, c.output))
    return out
  }
  const out = [item('普通输入', r.prompt_tokens - cached - written, c.input)]
  if (cached > 0) out.push(item('缓存读取', cached, c.cache_read))
  if (written - long > 0) out.push(item('30 分钟写入', written - long, rates.write))
  if (long > 0) out.push(item('12 小时写入', long, rates.writeLong))
  out.push(item(thoughts > 0 ? '输出 + 推理' : '输出', r.output_tokens + thoughts, c.output))
  // 联网搜索的单价是百万分之一美元每次，× 1000 得十亿分之一美元。
  if (c.web_search && r.web_search_calls > 0) {
    out.push({ label: `联网搜索 ${r.web_search_calls} 次 × ${fmtCost(c.web_search * 1000, true)}`, nanos: r.web_search_calls * c.web_search * 1000 })
  }
  return out
})
// tierText 是没价格时说明里的档位：标准档不写。
const tierText = computed(() => {
  const label = tierLabel(props.record.service_tier)
  return label ? `（${label}）` : ''
})
const reason = computed(() =>
  props.record.total_tokens > 0
    ? `记录时还没有 ${props.record.resolved_model || props.record.request_model}${tierText.value} 的价格，在设置 → 价格里设置后会补算。`
    : '没有 Token，不计费用。',
)
</script>

<template>
  <div v-if="cost" class="space-y-2 text-xs">
    <div class="flex flex-wrap items-center gap-1.5">
      <span class="text-muted-foreground">按</span>
      <span>{{ cost.model }}</span>
      <span class="text-muted-foreground">{{ cost.source === 'manual' ? '手动价' : '官方价' }}</span>
      <Badge v-if="cost.band" variant="outline" class="text-muted-foreground">{{ bandNames[cost.band] }}</Badge>
      <Badge v-if="cost.long" variant="outline" class="text-muted-foreground">长上下文价</Badge>
    </div>
    <dl class="space-y-1 tabular-nums">
      <div v-for="row in rows" :key="row.label" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">{{ row.label }}</dt>
        <dd>{{ fmtCost(row.nanos, true) }}</dd>
      </div>
      <div class="mt-1 flex justify-between gap-3 border-t pt-1.5 font-semibold">
        <dt>合计</dt>
        <dd>{{ fmtCost(cost.nanos, true) }}</dd>
      </div>
      <div v-if="rate > 0" class="flex justify-between gap-3">
        <dt class="text-muted-foreground">下游计费（{{ fmtMultiplier(rate) }}）</dt>
        <dd>{{ fmtCost(downstreamCost(cost.nanos, rate), true) }}</dd>
      </div>
    </dl>
    <p class="text-muted-foreground">
      单价为美元每百万 token<template v-if="cost.backfilled">；记录时还没有价格，之后补算</template>。
    </p>
  </div>
  <p v-else class="text-xs text-muted-foreground">{{ reason }}</p>
</template>
