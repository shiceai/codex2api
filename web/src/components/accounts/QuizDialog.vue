<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { LoaderCircle } from '@lucide/vue'
import { api, errorMessage, type Account, type QuizJob, type QuizQuestion } from '@/api/client'
import { accountLabel } from '@/lib/plan'
import { loadQuizPrefs, saveQuizPrefs } from '@/lib/quiz'
import { reasoningText } from '@/lib/usage'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import BaseDialog from '@/components/BaseDialog.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 发起降智检测：选题目、模型、推理强度和每道题答几次，开始后在后台跑（进度在顶栏）。一个账号时停用的也能检测；
// 多个账号时停用的、这个模型在冷却的由服务端跳过。选择记在浏览器本地，下次沿用。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ accounts: Account[]; questions: QuizQuestion[]; busy: boolean }>()
const emit = defineEmits<{ started: [job: QuizJob]; bank: [] }>()

const RUNS = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]

// 可选的模型：这些账号目录里模型的并集，带上有它的账号数；推理强度是有这个模型的账号报的档位并集。按模型最多的账号
// （一般是套餐最高的）的目录顺序排：上游目录把最强的模型排在前面，默认取第一个，混着 Free 号时也不会默认成 Free 号的模型。
const models = computed(() => {
  const out = new Map<string, { id: string; count: number; efforts: string[] }>()
  const byCatalog = [...props.accounts].sort((a, b) => (b.models?.length ?? 0) - (a.models?.length ?? 0))
  for (const a of byCatalog) {
    for (const m of a.models ?? []) {
      const e = out.get(m.id) ?? { id: m.id, count: 0, efforts: [] }
      e.count++
      for (const x of m.efforts ?? []) if (!e.efforts.includes(x)) e.efforts.push(x)
      out.set(m.id, e)
    }
  }
  return [...out.values()]
})

const picked = ref<string[]>([])
const model = ref('')
const effort = ref('')
const runs = ref('3')
const error = ref('')
const starting = ref(false)

const current = computed(() => models.value.find((m) => m.id === model.value))
const efforts = computed(() => current.value?.efforts ?? [])
const single = computed(() => props.accounts.length === 1)
const missing = computed(() => (current.value ? props.accounts.length - current.value.count : 0))
const total = computed(() => (props.accounts.length - missing.value) * picked.value.length * Number(runs.value))

// 推理强度默认 high（模型没有这一档时取最高档），记过的优先。
function pickEffort(remembered?: string) {
  const list = efforts.value
  if (!list.length) effort.value = ''
  else if (remembered && list.includes(remembered)) effort.value = remembered
  else effort.value = list.includes('high') ? 'high' : list[list.length - 1]!
}

// 每次打开都按记下的选择重来，选择不在可选范围时回到默认（内置题、目录里的第一个模型）。
watch(
  open,
  (o) => {
    if (!o) return
    const p = loadQuizPrefs()
    const ids = props.questions.map((q) => q.id)
    picked.value = (p.questions ?? []).filter((id) => ids.includes(id))
    if (!picked.value.length && ids.length) picked.value = [ids[0]!]
    model.value = models.value.some((m) => m.id === p.model) ? p.model! : (models.value[0]?.id ?? '')
    pickEffort(p.effort)
    runs.value = String(p.runs && RUNS.includes(p.runs) ? p.runs : 3)
    error.value = ''
  },
  { immediate: true },
)
watch(model, () => {
  if (!efforts.value.includes(effort.value)) pickEffort(effort.value)
})

function toggle(id: string, on: boolean | 'indeterminate') {
  picked.value = on === true ? [...picked.value, id] : picked.value.filter((x) => x !== id)
}

async function start() {
  starting.value = true
  error.value = ''
  // 题目按题库的顺序发，和勾选的先后无关。
  const questions = props.questions.map((q) => q.id).filter((id) => picked.value.includes(id))
  try {
    const job = await api.post<QuizJob>('/api/admin/quiz', {
      account_ids: props.accounts.map((a) => a.id),
      questions,
      model: model.value,
      effort: effort.value,
      runs: Number(runs.value),
    })
    saveQuizPrefs({ questions, model: model.value, effort: effort.value, runs: Number(runs.value) })
    emit('started', job)
    open.value = false
  } catch (e) {
    error.value = errorMessage(e)
  } finally {
    starting.value = false
  }
}
</script>

<template>
  <BaseDialog v-model:open="open" size="lg">
    <template #title>
      <span class="inline-flex items-center gap-0.5">
        降智检测
        <InfoPopover label="降智检测">
          <p>让账号答有标准答案的题，看答没答对、推理用了多少 Token。内置的糖果题是社区常用的测试题，答案是 21。</p>
          <p>请求只发题目，不带工具和系统提示；和正常请求一样记进用量，限流、封禁时同样冷却或停用账号。</p>
          <p>推理偏短：推理 Token 不到同一次检测里同一道题中位数的 1/3（至少 3 次有效回答才比）。最近 3 次有效回答答错 2 次以上或有推理偏短时，账号标成疑似降智，只作提示。</p>
        </InfoPopover>
      </span>
    </template>
    <template #description>
      <span v-if="single" class="wrap-anywhere">{{ accountLabel(accounts[0]!) }}</span>
      <template v-else>{{ accounts.length }} 个账号，停用、冷却中的跳过</template>
    </template>

    <div class="grid min-w-0 gap-4">
      <div class="grid gap-2">
        <div class="flex items-center justify-between gap-2">
          <Label>题目</Label>
          <Button variant="ghost" size="xs" @click="emit('bank')">题库</Button>
        </div>
        <div class="divide-y rounded-lg border">
          <label v-for="q in questions" :key="q.id" class="flex cursor-pointer items-start gap-3 px-3 py-2.5 text-sm">
            <Checkbox :model-value="picked.includes(q.id)" class="mt-0.5" @update:model-value="(v) => toggle(q.id, v)" />
            <span class="min-w-0 flex-1">
              <span class="block">{{ q.name }}</span>
              <span class="block truncate text-xs text-muted-foreground">答案 {{ q.answer }} · {{ q.match === 'exact' ? '完全一致' : '包含答案' }}</span>
            </span>
          </label>
        </div>
      </div>

      <div class="grid gap-4 sm:grid-cols-[1fr_auto_auto]">
        <div class="grid min-w-0 gap-2">
          <Label for="quiz-model">模型</Label>
          <Select v-model="model">
            <SelectTrigger id="quiz-model" class="w-full"><SelectValue placeholder="选择模型" /></SelectTrigger>
            <SelectContent class="max-h-72">
              <SelectItem v-for="m in models" :key="m.id" :value="m.id" class="*:[span]:last:flex-1">
                {{ m.id }}<span v-if="!single && m.count < accounts.length" class="ml-auto pl-2 text-muted-foreground tabular-nums">{{ m.count }}</span>
              </SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div v-if="efforts.length" class="grid gap-2">
          <Label for="quiz-effort">推理强度</Label>
          <Select v-model="effort">
            <SelectTrigger id="quiz-effort" class="w-full sm:w-32"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="e in efforts" :key="e" :value="e">{{ reasoningText(e) }}</SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div class="grid gap-2">
          <Label for="quiz-runs">每题次数</Label>
          <Select v-model="runs">
            <SelectTrigger id="quiz-runs" class="w-full sm:w-24"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="n in RUNS" :key="n" :value="String(n)">{{ n }}</SelectItem>
            </SelectContent>
          </Select>
        </div>
      </div>

      <p class="text-sm text-muted-foreground">
        共 {{ total }} 次请求，记进用量、消耗额度<template v-if="missing">；{{ missing }} 个账号没有这个模型，跳过</template>
      </p>
      <p v-if="busy" class="text-sm text-destructive">已有检测在进行，等它结束或停止后再开始。</p>
      <p v-else-if="error" class="text-sm text-destructive">{{ error }}</p>
    </div>

    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button :disabled="busy || starting || !model || !picked.length || !total" @click="start">
        <LoaderCircle v-if="starting" class="animate-spin" />开始检测
      </Button>
    </template>
  </BaseDialog>
</template>
