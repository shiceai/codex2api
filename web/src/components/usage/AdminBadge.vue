<script setup lang="ts">
import { computed } from 'vue'
import type { UsageRecord } from '@/api/client'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { adminKeyName } from '@/lib/usage'

// 用量列表里模型后面的管理端检测标记（灰色描边）：账号检测、降智检测，悬停看说明；客户端的请求不显示。
const props = defineProps<{ record: UsageRecord }>()

const name = computed(() => (props.record.api_key_id <= 0 ? adminKeyName(props.record.api_key_id) : ''))
</script>

<template>
  <Tooltip v-if="name">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" class="cursor-default text-muted-foreground">{{ name }}</Badge>
    </TooltipTrigger>
    <TooltipContent>账号页发起的检测，不计入概览</TooltipContent>
  </Tooltip>
</template>
