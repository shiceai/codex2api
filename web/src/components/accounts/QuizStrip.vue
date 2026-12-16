<script setup lang="ts">
import { computed } from 'vue'
import { Clock, LoaderCircle } from '@lucide/vue'
import type { QuizResult } from '@/api/client'
import { isShort, suspicion } from '@/lib/quiz'
import { reasoningText } from '@/lib/usage'
import { fmtAgo, fmtNum } from '@/lib/utils'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

// 账号最近的降智检测：每次答题一个小竖条（旧的在左），绿色答对、橙色答对但推理偏短、红色答错、灰色没答成；右边是有效回答
// 里答对的比例，疑似降智时变红。检测中的账号前面转圈（排队时是时钟）。点击打开答题记录。
const props = defineProps<{ results: QuizResult[]; pending?: 'running' | 'queued' }>()
defineEmits<{ open: [] }>()

const bars = computed(() => [...props.results].reverse())
const valid = computed(() => props.results.filter((r) => r.outcome !== 'failed'))
const correct = computed(() => valid.value.filter((r) => r.outcome === 'correct').length)
const failed = computed(() => props.results.length - valid.value.length)
const suspect = computed(() => suspicion(props.results))
const latest = computed(() => props.results[0])

function barClass(r: QuizResult) {
  if (r.outcome === 'wrong') return 'bg-red-500'
  if (r.outcome === 'failed') return 'bg-muted-foreground/30'
  return isShort(r) ? 'bg-amber-500' : 'bg-emerald-500'
}
const pendingText = computed(() => (props.pending === 'running' ? '正在答题' : props.pending === 'queued' ? '排队等待答题' : ''))
</script>

<template>
  <Tooltip>
    <TooltipTrigger as-child>
      <button
        type="button"
        class="inline-flex items-center gap-1.5 rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
        :aria-label="`降智检测：${suspect ? '疑似降智，' : ''}${valid.length ? `答对 ${correct}/${valid.length}` : pendingText || '没有有效回答'}，点开查看记录`"
        @click="$emit('open')"
      >
        <LoaderCircle v-if="pending === 'running'" class="size-3.5 animate-spin text-muted-foreground" />
        <Clock v-else-if="pending === 'queued'" class="size-3.5 text-muted-foreground" />
        <span v-if="bars.length" class="flex items-center gap-0.5" aria-hidden="true">
          <span v-for="r in bars" :key="r.id" :class="['h-3.5 w-1.5 rounded-[2px]', barClass(r)]" />
        </span>
        <span
          v-if="valid.length"
          :class="['text-xs tabular-nums', suspect ? 'font-semibold text-red-600 dark:text-red-400' : 'text-muted-foreground']"
        >
          {{ correct }}/{{ valid.length }}
        </span>
        <span v-else-if="!pending && results.length" class="text-xs text-muted-foreground">失败</span>
      </button>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <p v-if="pendingText">{{ pendingText }}</p>
        <template v-if="latest">
          <p>
            最近 {{ results.length }} 次：答对 {{ correct }}、答错 {{ valid.length - correct }}<template v-if="failed">、失败 {{ failed }}</template>
          </p>
          <p>
            {{ fmtAgo(latest.created_at) }}：{{ latest.question_name }} · {{ latest.model }}<template v-if="latest.effort"> · {{ reasoningText(latest.effort) }}</template>
            <template v-if="latest.outcome !== 'failed'">，推理 {{ fmtNum(latest.reasoning_tokens) }} Token{{ isShort(latest) ? '（偏短）' : '' }}</template>
          </p>
          <p v-if="suspect" class="font-semibold">疑似降智：{{ suspect }}</p>
        </template>
        <p class="opacity-70">点击查看答题记录</p>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
