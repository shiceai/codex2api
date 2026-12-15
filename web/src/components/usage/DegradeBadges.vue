<script setup lang="ts">
import { computed } from 'vue'
import type { UsageRecord } from '@/api/client'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { reasoningRemovedText, servedOther } from '@/lib/usage'

// 用量列表里模型后面的降智标记（琥珀色）：上游把请求换成了别的模型时"换了模型"，上游删掉了回放的推理时"丢了推理"，
// 悬停看实际模型和原因；没有时不显示。
const props = defineProps<{ record: UsageRecord }>()

const rerouted = computed(() => servedOther(props.record))
const removed = computed(() => reasoningRemovedText(props.record.detail?.reasoning_removed))
const tone = 'cursor-default border-amber-300 text-amber-700 dark:border-amber-500/40 dark:text-amber-400'
</script>

<template>
  <Tooltip v-if="rerouted">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" :class="tone">换了模型</Badge>
    </TooltipTrigger>
    <TooltipContent>上游实际用的是 {{ record.upstream_model }}</TooltipContent>
  </Tooltip>
  <Tooltip v-if="removed">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" :class="tone">丢了推理</Badge>
    </TooltipTrigger>
    <TooltipContent>上游删掉了回放的推理：{{ removed }}</TooltipContent>
  </Tooltip>
</template>
