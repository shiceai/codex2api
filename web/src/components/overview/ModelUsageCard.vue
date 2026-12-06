<script setup lang="ts">
import { computed } from 'vue'
import type { ModelStat } from '@/api/client'
import { fmtCost } from '@/lib/cost'
import { fmtCreditUsage } from '@/lib/quota'
import { creditTip, useCreditPrice } from '@/lib/metering'
import { fmtNum, fmtTokens } from '@/lib/utils'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'

// 概览的"今日模型用量"：按请求数排的前几个模型（客户端请求的模型名），条形是占今日请求的比例，下面是 Token、
// credit 和按官方价算的费用，两者并列看各模型的比值。
const props = defineProps<{ models: ModelStat[] }>()

const LIMIT = 6
const creditPrice = useCreditPrice()
const total = computed(() => props.models.reduce((a, m) => a + m.requests, 0))
const rows = computed(() =>
  props.models.slice(0, LIMIT).map((m) => ({ ...m, share: total.value ? (m.requests / total.value) * 100 : 0 })),
)
const more = computed(() => Math.max(0, props.models.length - LIMIT))
</script>

<template>
  <Card class="min-w-0">
    <CardHeader>
      <CardTitle>今日模型用量</CardTitle>
    </CardHeader>
    <CardContent>
      <ul v-if="rows.length" class="space-y-3.5">
        <li v-for="m in rows" :key="m.model" class="min-w-0">
          <div class="flex items-baseline gap-3 text-sm">
            <span class="min-w-0 flex-1 truncate" :title="m.model">{{ m.model }}</span>
            <span class="shrink-0 font-semibold tabular-nums">{{ fmtNum(m.requests) }}</span>
          </div>
          <div class="mt-1.5 h-1.5 overflow-hidden rounded-full bg-muted" :title="`占今日请求 ${m.share.toFixed(1)}%`">
            <div class="h-full rounded-full bg-cat-1" :style="{ width: `${Math.max(m.share, 1)}%` }" />
          </div>
          <div class="mt-1 flex gap-3 text-xs text-muted-foreground tabular-nums">
            <span>{{ fmtTokens(m.total_tokens) }} Token</span>
            <span :title="creditTip(m.credits, creditPrice) || undefined">{{ fmtCreditUsage(m.credits) }} credit</span>
            <span class="ml-auto" :class="m.cost_nanos != null && 'text-foreground'">{{ fmtCost(m.cost_nanos) }}</span>
          </div>
        </li>
      </ul>
      <p v-else class="py-8 text-center text-sm text-muted-foreground">今天还没有请求</p>
      <p v-if="more" class="mt-3 text-xs text-muted-foreground">另有 {{ more }} 个模型</p>
    </CardContent>
  </Card>
</template>
