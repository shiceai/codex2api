<script setup lang="ts">
import { computed } from 'vue'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import DotBadge from './DotBadge.vue'

// 启用/停用状态：启用为绿点，手动停用为灰点。系统自动停用的（带原因）是红点，按原因写成短名称（已封禁、Key 失效），
// 表示要人处理；悬停显示完整原因。原因是后端 relay 记下的原文（relay.ReasonSuspended、ReasonInvalidKey），这里按其中的关键字认。
const props = defineProps<{ enabled: boolean; reason?: string }>()

const autoLabels: [string, string][] = [
  ['suspended', '已封禁'],
  ['API Key 无效', 'Key 失效'],
]

const autoLabel = computed(() => {
  const r = props.reason
  if (props.enabled || !r) return ''
  return autoLabels.find(([code]) => r.includes(code))?.[1] ?? '自动停用'
})
</script>

<template>
  <Tooltip v-if="autoLabel">
    <TooltipTrigger as-child>
      <DotBadge tone="danger" tabindex="0" class="cursor-help outline-none focus-visible:ring-2 focus-visible:ring-ring/50">{{ autoLabel }}</DotBadge>
    </TooltipTrigger>
    <TooltipContent>停用原因：{{ reason }}</TooltipContent>
  </Tooltip>
  <DotBadge v-else :tone="enabled ? 'success' : 'muted'">{{ enabled ? '启用' : '停用' }}</DotBadge>
</template>
