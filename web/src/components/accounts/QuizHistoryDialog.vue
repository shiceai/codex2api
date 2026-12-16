<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Brain, ChevronRight } from '@lucide/vue'
import { api, errorMessage, type Account, type QuizResult } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { accountLabel } from '@/lib/plan'
import { answerSummary, isShort, outcomeLabels, outcomeTones, suspicion } from '@/lib/quiz'
import { toastError } from '@/lib/toast'
import { reasoningText, resultLabel } from '@/lib/usage'
import { cn, fmtDuration, fmtNum, fmtShortTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import BaseDialog from '@/components/BaseDialog.vue'
import CopyId from '@/components/CopyId.vue'
import DotBadge from '@/components/DotBadge.vue'
import HttpStatus from '@/components/HttpStatus.vue'

// 账号的降智检测记录（最近 50 次）：按检测分组，新的检测在前，组标题写时间、模型、推理强度和推理中位数；每次答题一行：
// 结果、推理 Token（偏短的标橙）、耗时和回答的第一句（没答成时是失败原因），点开看回答全文、正确答案和请求 ID。
// 账号表的检测结果点开；底部可以再检测或清空记录。version 变了（检测进行中又答完一道）时重新加载。account 为空时关闭。
const account = defineModel<Account | null>('account', { required: true })
const props = defineProps<{ version: number }>()
const emit = defineEmits<{ quiz: [account: Account]; cleared: [] }>()
const confirm = useConfirm()

// 关闭时保留最后显示的账号，淡出动画里不变空。
const shown = ref<Account | null>(null)
const results = ref<QuizResult[]>([])
const loading = ref(false)
const error = ref('')
const expanded = ref(new Set<number>())

async function load(id: number) {
  loading.value = true
  try {
    results.value = (await api.get<{ results: QuizResult[] }>(`/api/admin/accounts/${id}/quiz`)).results ?? []
    error.value = ''
  } catch (e) {
    error.value = errorMessage(e)
  } finally {
    loading.value = false
  }
}
watch(
  account,
  (a, old) => {
    if (!a) return
    shown.value = a
    if (a.id !== old?.id) {
      results.value = []
      expanded.value = new Set()
      load(a.id)
    }
  },
  { immediate: true },
)
watch(
  () => props.version,
  () => account.value && load(account.value.id),
)

const suspect = computed(() => suspicion(results.value))

// 一次检测的记录：start 是第一道题答完的时间；只有一道题时 median 是它的推理中位数（写在组标题），行里不写题目名，
// 多道题时各行写题目名、中位数在展开里。
interface Batch {
  id: number
  start: number
  model: string
  effort?: string
  multi: boolean
  median?: number
  items: QuizResult[]
}
// 接口给的记录新的在前，同一次检测的挨着：组按新的在前，组内按答题顺序。
const batches = computed(() => {
  const out: Batch[] = []
  for (const r of results.value) {
    let b = out[out.length - 1]
    if (!b || b.id !== r.batch_id) {
      b = { id: r.batch_id, start: r.created_at, model: r.model, effort: r.effort, multi: false, items: [] }
      out.push(b)
    }
    b.items.unshift(r)
    b.start = r.created_at
  }
  for (const b of out) {
    b.multi = new Set(b.items.map((r) => r.question)).size > 1
    if (!b.multi) b.median = b.items.find((r) => r.reasoning_median)?.reasoning_median
  }
  return out
})

function toggle(id: number) {
  const next = new Set(expanded.value)
  if (!next.delete(id)) next.add(id)
  expanded.value = next
}
const servedOther = (r: QuizResult) => !!r.served_model && r.served_model.toLowerCase() !== r.model.toLowerCase()
const failure = (r: QuizResult) =>
  [r.error_kind ? resultLabel(r.error_kind) : '', r.error ?? ''].filter(Boolean).join('：') || '没答成'

async function clear() {
  const a = account.value
  if (!a) return
  const ok = await confirm({
    title: `清空 ${accountLabel(a)} 的检测记录？`,
    description: '账号表和这里都不再显示这些记录，用量记录保留。',
    confirmText: '清空',
    destructive: true,
  })
  if (!ok) return
  try {
    await api.del(`/api/admin/accounts/${a.id}/quiz`)
    results.value = []
    emit('cleared')
  } catch (e) {
    toastError(`清空检测记录失败：${accountLabel(a)}`, e)
  }
}
</script>

<template>
  <BaseDialog :open="!!account" title="检测记录" size="xl" @update:open="(v) => !v && (account = null)">
    <template v-if="shown" #description>
      <span class="wrap-anywhere">{{ accountLabel(shown) }}</span>
    </template>

    <div class="grid min-w-0 gap-3">
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
      <p v-if="suspect" class="text-sm font-semibold text-red-600 dark:text-red-400">疑似降智：{{ suspect }}</p>
      <p v-if="!results.length && !loading && !error" class="py-6 text-center text-sm text-muted-foreground">还没有检测记录</p>
      <section v-for="b in batches" :key="b.id" class="overflow-hidden rounded-lg border">
        <header class="flex flex-wrap gap-x-1.5 border-b bg-muted/40 px-3 py-1.5 text-xs text-muted-foreground tabular-nums">
          <span>{{ fmtShortTime(b.start) }}</span>
          <span>· {{ b.model }}</span>
          <span v-if="b.effort">· {{ reasoningText(b.effort) }}</span>
          <span v-if="b.median">· 推理中位数 {{ fmtNum(b.median) }}</span>
        </header>
        <div class="divide-y">
          <div v-for="r in b.items" :key="r.id" class="text-sm">
            <button
              type="button"
              class="flex w-full items-center gap-2 px-3 py-2 text-left outline-none hover:bg-muted/40 focus-visible:bg-muted/40"
              :aria-expanded="expanded.has(r.id)"
              @click="toggle(r.id)"
            >
              <DotBadge :tone="outcomeTones[r.outcome]" class="shrink-0">{{ outcomeLabels[r.outcome] }}</DotBadge>
              <!-- 宽屏时题目名、推理、耗时各占固定宽度，回答摘要对齐成一列；手机上摘要换到下一行 -->
              <span class="min-w-0 flex-1 sm:flex sm:items-center sm:gap-3">
                <span v-if="b.multi" class="block truncate sm:w-24 sm:shrink-0">{{ r.question_name }}</span>
                <span v-if="r.outcome !== 'failed'" class="flex shrink-0 gap-3 text-xs text-muted-foreground tabular-nums">
                  <span :class="['sm:w-32', isShort(r) && 'text-amber-700 dark:text-amber-400']">推理 {{ fmtNum(r.reasoning_tokens) }}<template v-if="isShort(r)">（偏短）</template></span>
                  <span class="sm:w-14 sm:text-right">{{ fmtDuration(r.duration_ms) }}</span>
                </span>
                <span v-if="r.outcome === 'failed'" class="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
                  <HttpStatus v-if="r.status" :code="r.status" class="shrink-0" />
                  <span class="truncate">{{ failure(r) }}</span>
                </span>
                <span v-else class="block truncate max-sm:mt-0.5">{{ answerSummary(r.answer ?? '') }}</span>
              </span>
              <ChevronRight :class="cn('size-4 shrink-0 text-muted-foreground transition-transform', expanded.has(r.id) && 'rotate-90')" />
            </button>
            <div v-if="expanded.has(r.id)" class="space-y-2 px-3 pb-3">
              <p
                v-if="r.outcome !== 'failed'"
                class="max-h-64 overflow-y-auto rounded-md bg-muted/50 px-2.5 py-2 text-xs whitespace-pre-wrap wrap-anywhere"
              >{{ r.answer }}</p>
              <p v-else class="text-xs wrap-anywhere text-muted-foreground">{{ failure(r) }}</p>
              <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground tabular-nums">
                <span>正确答案 {{ r.expected }}</span>
                <span v-if="b.multi && r.reasoning_median">推理中位数 {{ fmtNum(r.reasoning_median) }}</span>
                <span v-if="servedOther(r)">上游实际模型 {{ r.served_model }}</span>
                <span v-if="r.outcome === 'failed'">耗时 {{ fmtDuration(r.duration_ms) }}</span>
                <span v-if="r.request_id" class="inline-flex items-center gap-1">请求 ID <CopyId :id="r.request_id" /></span>
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>

    <template #footer>
      <Button v-if="results.length" variant="ghost" class="text-destructive hover:bg-destructive/10 hover:text-destructive sm:mr-auto" @click="clear">
        清空记录
      </Button>
      <Button variant="outline" @click="account = null">关闭</Button>
      <Button v-if="shown" @click="emit('quiz', shown)"><Brain />检测</Button>
    </template>
  </BaseDialog>
</template>
