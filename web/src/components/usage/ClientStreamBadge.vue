<script setup lang="ts">
import type { UsageRecord } from '@/api/client'
import { clientWS } from '@/lib/usage'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 用量列表里模型后面的客户端连接标签：客户端经 WebSocket 连进来时写"ws"（都是流式），其余流式请求写"流"，非流式不显示。
defineProps<{ record: UsageRecord }>()
</script>

<template>
  <Tooltip v-if="clientWS(record)">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" class="cursor-default text-muted-foreground">ws</Badge>
    </TooltipTrigger>
    <TooltipContent>客户端经 WebSocket 连接</TooltipContent>
  </Tooltip>
  <Badge v-else-if="record.stream" variant="outline" class="text-muted-foreground">流</Badge>
</template>
