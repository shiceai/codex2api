<script setup lang="ts">
import { computed } from 'vue'
import type { UsageRecord } from '@/api/client'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { adminKeyName, imageBadge, imageNotes } from '@/lib/usage'

// 用量列表里模型后面的请求类别标记（灰色描边）：管理端发起的检测（账号检测、降智检测），生图、改图写上尺寸和张数，
// 悬停看说明或其余参数；别的请求不显示。
const props = defineProps<{ record: UsageRecord }>()

const admin = computed(() => (props.record.api_key_id <= 0 ? adminKeyName(props.record.api_key_id) : ''))
const image = computed(() => props.record.detail?.image)
const notes = computed(() => (image.value ? imageNotes(image.value) : []))
const tone = 'cursor-default text-muted-foreground'
</script>

<template>
  <Tooltip v-if="admin">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" :class="tone">{{ admin }}</Badge>
    </TooltipTrigger>
    <TooltipContent>账号页发起的检测，不计入概览</TooltipContent>
  </Tooltip>
  <Tooltip v-else-if="image && notes.length">
    <TooltipTrigger as-child>
      <Badge tabindex="0" variant="outline" :class="tone">{{ imageBadge(image) }}</Badge>
    </TooltipTrigger>
    <TooltipContent>
      <div v-for="n in notes" :key="n">{{ n }}</div>
    </TooltipContent>
  </Tooltip>
  <Badge v-else-if="image" variant="outline" :class="tone">{{ imageBadge(image) }}</Badge>
</template>
