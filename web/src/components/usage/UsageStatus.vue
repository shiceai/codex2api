<script setup lang="ts">
import { computed } from 'vue'
import type { UsageLog } from '@/api/client'
import HttpStatus from '@/components/HttpStatus.vue'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { resultLabel, sourceHints, sourceLabels, stopReasonInfo } from '@/lib/usage'

// 用量记录的状态码。失败的在状态码后面用标签标出来源（上游、网关、网络、客户端），悬停显示来源、失败分类、上游原因码和说明；
// 成功但中途重试过的（换号，或代理偶发连不上时同一账号再试），悬停显示前面每次失败的账号和分类。状态码保持在列的正中，成功、失败上下对齐。
// 完整的尝试列表在详情弹窗里。成功但回复不完整的（截断、拒答、上下文已满）在状态码后面用琥珀色标签标出，悬停看说明。
// inline 用在手机卡片上（没有悬停）：来源和失败分类、不完整的原因直接写在状态码左边。
const props = defineProps<{ record: UsageLog; inline?: boolean }>()

const attempts = computed(() => props.record.detail?.attempts ?? [])
// 老记录没有失败原因（kind 为空），不显示悬停说明。
const failure = computed(() => (props.record.detail?.error?.kind ? props.record.detail.error : undefined))
// 成功前失败的尝试（最后一次是成功的那次）。
const retried = computed(() => (failure.value ? [] : attempts.value.slice(0, -1).filter((a) => a.result !== 'success')))
const source = computed(() => props.record.source)
// 回复不完整的结束原因（失败的记录没有结束原因）。
const stop = computed(() => {
  const info = stopReasonInfo(props.record.detail?.stop_reason)
  return info?.short ? info : undefined
})
// 状态码后面的标签：失败的来源，或回复不完整的原因。
const tag = computed(() => (source.value ? sourceLabels[source.value] : stop.value?.short))
// 来源加失败分类的写法：客户端来源只有"客户端取消"一种，不重复写来源（手机卡片写分类，悬停写来源说明）。
const inlineText = computed(() => {
  const f = failure.value
  if (!f) return ''
  const kind = resultLabel(f.kind)
  return source.value && source.value !== 'client' ? `${sourceLabels[source.value]} · ${kind}` : kind
})
const tipTitle = computed(() => {
  const f = failure.value
  if (!f) return ''
  const kind = resultLabel(f.kind)
  if (!source.value) return kind
  return source.value === 'client' ? sourceHints.client : `${sourceHints[source.value]} · ${kind}`
})
</script>

<template>
  <span class="inline-flex items-center gap-1.5">
    <span v-if="inline && failure" class="text-xs text-muted-foreground">{{ inlineText }}</span>
    <span v-else-if="inline && stop" class="text-xs text-amber-600 dark:text-amber-400">{{ stop.short }}</span>
    <!-- 表格里：来源或回复不完整的标签跟在状态码后面；左边放一个看不见的同样标签，让状态码落在列的正中，和成功的上下对齐 -->
    <Badge v-if="!inline && tag" variant="outline" class="invisible" aria-hidden="true">{{ tag }}</Badge>
    <Tooltip v-if="!inline && (failure || retried.length)">
      <TooltipTrigger as-child>
        <span tabindex="0" class="cursor-default rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring/50">
          <HttpStatus :code="record.status_code" />
        </span>
      </TooltipTrigger>
      <TooltipContent class="block max-w-80 space-y-1">
        <template v-if="failure">
          <div class="font-semibold">
            {{ tipTitle }}<span v-if="failure.reason" class="ml-1.5 font-normal opacity-70">{{ failure.reason }}</span>
          </div>
          <div v-if="failure.message" class="line-clamp-4 break-words">{{ failure.message }}</div>
          <div v-if="attempts.length > 1" class="opacity-70">共尝试 {{ attempts.length }} 次</div>
        </template>
        <template v-else>
          <div class="font-semibold">重试 {{ retried.length }} 次后成功</div>
          <div v-for="a in retried" :key="a.try" class="break-all">{{ a.account || `#${a.account_id}` }}：{{ resultLabel(a.result) }}</div>
        </template>
      </TooltipContent>
    </Tooltip>
    <HttpStatus v-else :code="record.status_code" />
    <Badge v-if="!inline && source" variant="outline" class="text-muted-foreground">{{ sourceLabels[source] }}</Badge>
    <Tooltip v-else-if="!inline && stop">
      <TooltipTrigger as-child>
        <Badge tabindex="0" variant="outline" class="cursor-default text-amber-600 outline-none focus-visible:ring-2 focus-visible:ring-ring/50 dark:text-amber-400">{{ stop.short }}</Badge>
      </TooltipTrigger>
      <TooltipContent class="block max-w-80 space-y-1">
        <div class="font-semibold">{{ stop.label }}</div>
        <div>{{ stop.hint }}</div>
        <div class="opacity-70">
          {{ record.detail?.stop_reason }}<template v-if="record.detail?.upstream_stop_reason"> · 上游 {{ record.detail.upstream_stop_reason }}</template>
        </div>
      </TooltipContent>
    </Tooltip>
  </span>
</template>
