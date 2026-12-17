<script setup lang="ts">
import type { UsageRecord } from '@/api/client'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 用量列表里模型后面的点数标记（灰色描边）：套餐额度用完后扣点数放行的请求，悬停看说明。
defineProps<{ record: UsageRecord }>()
</script>

<template>
  <Tooltip v-if="record.credits">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" class="cursor-default text-muted-foreground">点数</Badge>
    </TooltipTrigger>
    <TooltipContent>套餐额度用完后扣点数放行，不计入额度预测</TooltipContent>
  </Tooltip>
</template>
