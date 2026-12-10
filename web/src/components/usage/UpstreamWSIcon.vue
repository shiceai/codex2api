<script setup lang="ts">
import { Cable } from '@lucide/vue'
import type { UsageTransport } from '@/api/client'
import { upstreamWSText } from '@/lib/usage'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 用量列表里账号后面的上游连接标记：和上游走 WebSocket 时显示灰色连线图标，悬停看连接是复用还是新建、发的是新增内容
// 还是完整对话；走 HTTP 是基础形态，不显示。
defineProps<{ transport: UsageTransport }>()
</script>

<template>
  <Tooltip v-if="transport.upstream === 'websocket'">
    <TooltipTrigger as-child>
      <span
        tabindex="0"
        aria-label="上游 WebSocket"
        class="inline-flex shrink-0 cursor-default rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        <Cable class="size-3.5 text-muted-foreground" />
      </span>
    </TooltipTrigger>
    <TooltipContent class="block max-w-80">
      <div>上游 WebSocket</div>
      <div>{{ upstreamWSText(transport) }}</div>
    </TooltipContent>
  </Tooltip>
</template>
