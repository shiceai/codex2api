<script setup lang="ts">
import type { UsageTransport } from '@/api/client'
import { upstreamWSText } from '@/lib/usage'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 用量列表里账号后面的上游连接标签：和上游走 WebSocket 时显示，只发了新增内容的写"ws 续接"，其余写"ws"；悬停看连接是
// 复用还是新建、发的是新增内容还是完整对话。走 HTTP 是基础形态，不显示。
defineProps<{ transport: UsageTransport }>()
</script>

<template>
  <Tooltip v-if="transport.upstream === 'websocket'">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" class="shrink-0 cursor-default text-muted-foreground">
        {{ transport.incremental ? 'ws 续接' : 'ws' }}
      </Badge>
    </TooltipTrigger>
    <TooltipContent class="block max-w-80">上游 WebSocket：{{ upstreamWSText(transport) }}</TooltipContent>
  </Tooltip>
</template>
