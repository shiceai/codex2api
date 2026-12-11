<script setup lang="ts">
import { fmtAgo, fmtTime } from '@/lib/utils'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 账号套餐：显示上游给的套餐名。compact 时是账号名后面的小胶囊，还没查过额度时不显示；否则还没查过时显示"—"。
// 悬停看套餐、订阅到期时间和查询时间。
defineProps<{ plan: string; checkedAt?: number; expiresAt?: number; compact?: boolean }>()
</script>

<template>
  <span v-if="!plan && !compact" class="text-muted-foreground">—</span>
  <Tooltip v-else-if="plan">
    <TooltipTrigger as-child>
      <span class="inline-flex cursor-default items-center whitespace-nowrap">
        <Badge v-if="compact" variant="outline" class="font-normal">{{ plan }}</Badge>
        <template v-else>{{ plan }}</template>
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <div>套餐：{{ plan }}</div>
        <div v-if="expiresAt">订阅到期：{{ fmtTime(expiresAt) }}</div>
        <div v-if="checkedAt" class="opacity-70">查询于 {{ fmtAgo(checkedAt) }}</div>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
