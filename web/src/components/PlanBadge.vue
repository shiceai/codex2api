<script setup lang="ts">
import { computed } from 'vue'
import type { Subscription } from '@/api/client'
import { fmtAgo } from '@/lib/utils'
import { planName, planShort } from '@/lib/plan'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 账号套餐：显示订阅名（如 KIRO PRO）。compact 时是账号名后面的小胶囊，名称缩短（KIRO PRO 写 Pro），还没查过额度时
// 不显示；否则还没查过时显示"—"。悬停看订阅全称和查询时间。
const props = defineProps<{ subscription: Subscription | null; compact?: boolean }>()

const name = computed(() => (props.subscription ? planName(props.subscription) : '—'))
const shortName = computed(() => (props.subscription ? planShort(props.subscription.title, props.subscription.tier) : '—'))
</script>

<template>
  <span v-if="!subscription && !compact" class="text-muted-foreground">—</span>
  <Tooltip v-else-if="subscription && subscription.title">
    <TooltipTrigger as-child>
      <span class="inline-flex cursor-default items-center whitespace-nowrap">
        <Badge v-if="compact" variant="outline" class="font-normal">{{ shortName }}</Badge>
        <template v-else>{{ name }}</template>
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <div>订阅：{{ subscription.title }}</div>
        <div class="opacity-70">查询于 {{ fmtAgo(subscription.checked_at) }}</div>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
