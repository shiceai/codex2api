<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Brain } from '@lucide/vue'
import { api, errorMessage, type Account, type QuizResult } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { accountLabel } from '@/lib/plan'
import { isShort, outcomeLabels, outcomeTones, suspicion } from '@/lib/quiz'
import { toastError } from '@/lib/toast'
import { reasoningText, resultLabel } from '@/lib/usage'
import { fmtDuration, fmtNum, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import BaseDialog from '@/components/BaseDialog.vue'
import DotBadge from '@/components/DotBadge.vue'
import HttpStatus from '@/components/HttpStatus.vue'

// 账号的降智检测记录（最近 50 次，新的在前）：每次答题的结果、题目、模型和推理强度、推理 Token（和同一次检测的中位数比，
// 偏短的标橙）、耗时、回答（点开看全文）或失败原因。账号表的检测结果点开；底部可以再检测或清空记录。
// version 变了（检测进行中又答完一道）时重新加载。account 为空时关闭。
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
function toggle(id: number) {
  const next = new Set(expanded.value)
  if (!next.delete(id)) next.add(id)
  expanded.value = next
}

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
      <div v-if="results.length" class="divide-y rounded-lg border">
        <div v-for="r in results" :key="r.id" class="space-y-1.5 px-3 py-2.5 text-sm">
          <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
            <DotBadge :tone="outcomeTones[r.outcome]">{{ outcomeLabels[r.outcome] }}</DotBadge>
            <span>{{ r.question_name }}</span>
            <span class="text-muted-foreground">{{ r.model }}<template v-if="r.effort"> · {{ reasoningText(r.effort) }}</template></span>
            <span class="ml-auto text-xs text-muted-foreground tabular-nums">{{ fmtTime(r.created_at) }}</span>
          </div>
          <div class="flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground tabular-nums">
            <span v-if="r.outcome !== 'failed'" :class="isShort(r) && 'text-amber-700 dark:text-amber-400'">
              推理 {{ fmtNum(r.reasoning_tokens) }} Token<template v-if="r.reasoning_median">（中位数 {{ fmtNum(r.reasoning_median) }}<template v-if="isShort(r)">，偏短</template>）</template>
            </span>
            <span>耗时 {{ fmtDuration(r.duration_ms) }}</span>
            <span>答案 {{ r.expected }}</span>
            <span v-if="r.served_model && r.served_model.toLowerCase() !== r.model.toLowerCase()">上游报的模型 {{ r.served_model }}</span>
          </div>
          <div v-if="r.outcome === 'failed'" class="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            <HttpStatus v-if="r.status" :code="r.status" />
            <span class="wrap-anywhere">{{ r.error_kind ? resultLabel(r.error_kind) : '' }}<template v-if="r.error_kind && r.error">：</template>{{ r.error }}</span>
          </div>
          <button
            v-else
            type="button"
            :class="['block w-full rounded-sm text-left text-xs wrap-anywhere outline-none focus-visible:ring-2 focus-visible:ring-ring/50', expanded.has(r.id) ? 'whitespace-pre-wrap' : 'line-clamp-2']"
            :title="expanded.has(r.id) ? '收起' : '展开全文'"
            @click="toggle(r.id)"
          >
            {{ r.answer }}
          </button>
        </div>
      </div>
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
