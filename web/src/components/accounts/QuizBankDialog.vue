<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { LoaderCircle, Pencil, Plus, Trash2 } from '@lucide/vue'
import { api, errorMessage, type QuizQuestion } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import BaseDialog from '@/components/BaseDialog.vue'
import IconAction from '@/components/IconAction.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'

// 降智检测的题库：内置题只能看，自定义题最多 20 道，可以添加、修改、删除。列表和编辑表单在同一个弹窗里切换，
// 保存、删除即时生效（整体替换题库）。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ questions: QuizQuestion[] }>()
const emit = defineEmits<{ saved: [questions: QuizQuestion[]] }>()
const confirm = useConfirm()

const MAX = 20
const custom = computed(() => props.questions.filter((q) => !q.builtin))
const matchOptions = [
  { value: 'contains', label: '包含答案' },
  { value: 'exact', label: '完全一致' },
] as const
const matchHints = {
  contains: '回答里有答案就算对，数字前后不能紧挨别的数字',
  exact: '去掉首尾空白后和答案一样才算对',
}

// editing 是正在编辑的题（新题的 id 为空），为 null 时显示列表。
const editing = ref<QuizQuestion | null>(null)
const busy = ref(false)
const error = ref('')
watch(open, (o) => {
  if (o) {
    editing.value = null
    error.value = ''
  }
})

function edit(q?: QuizQuestion) {
  editing.value = q ? { ...q } : { id: '', name: '', prompt: '', answer: '', match: 'contains' }
  error.value = ''
}

async function save(list: QuizQuestion[]): Promise<boolean> {
  busy.value = true
  try {
    const res = await api.put<{ questions: QuizQuestion[] }>('/api/admin/quiz/questions', { questions: list })
    emit('saved', res.questions)
    return true
  } catch (e) {
    if (editing.value) error.value = errorMessage(e)
    else toastError('保存题库失败', e)
    return false
  } finally {
    busy.value = false
  }
}
async function submit() {
  const q = editing.value
  if (!q) return
  const list = q.id ? custom.value.map((x) => (x.id === q.id ? q : x)) : [...custom.value, q]
  if (await save(list)) editing.value = null
}
async function remove(q: QuizQuestion) {
  const ok = await confirm({ title: `删除题目"${q.name}"？`, description: '已有的检测记录保留。', confirmText: '删除', destructive: true })
  if (ok) await save(custom.value.filter((x) => x.id !== q.id))
}
const valid = computed(() => !!editing.value?.name.trim() && !!editing.value.prompt.trim() && !!editing.value.answer.trim())
</script>

<template>
  <BaseDialog v-model:open="open" :title="editing ? (editing.id ? '修改题目' : '添加题目') : '题库'" size="lg">
    <template v-if="!editing" #description>内置题不能改，自定义题最多 {{ MAX }} 道</template>

    <div v-if="!editing" class="divide-y rounded-lg border">
      <div v-for="q in questions" :key="q.id" class="flex items-start gap-2 px-3 py-2.5 text-sm">
        <div class="min-w-0 flex-1 space-y-0.5">
          <div class="flex items-center gap-2">
            <span>{{ q.name }}</span>
            <span v-if="q.builtin" class="text-xs text-muted-foreground">内置</span>
          </div>
          <p class="truncate text-xs text-muted-foreground">答案 {{ q.answer }} · {{ q.match === 'exact' ? '完全一致' : '包含答案' }}</p>
          <p class="line-clamp-2 text-xs wrap-anywhere text-muted-foreground">{{ q.prompt }}</p>
        </div>
        <div v-if="!q.builtin" class="-mr-1 flex shrink-0">
          <IconAction label="修改" :disabled="busy" @click="edit(q)"><Pencil /></IconAction>
          <IconAction label="删除" tone="danger" :disabled="busy" @click="remove(q)"><Trash2 /></IconAction>
        </div>
      </div>
    </div>

    <div v-else class="grid min-w-0 gap-4">
      <div class="grid gap-2">
        <Label for="quiz-q-name">名称</Label>
        <Input id="quiz-q-name" v-model="editing.name" maxlength="30" />
      </div>
      <div class="grid gap-2">
        <Label for="quiz-q-prompt">题目</Label>
        <Textarea id="quiz-q-prompt" v-model="editing.prompt" rows="8" maxlength="8000" class="max-h-80" />
        <p class="text-xs text-muted-foreground">原样发给模型，写明只回复答案更好判</p>
      </div>
      <div class="grid gap-2">
        <Label for="quiz-q-answer">答案</Label>
        <Input id="quiz-q-answer" v-model="editing.answer" maxlength="200" />
      </div>
      <div class="grid gap-2">
        <SegmentedControl v-model="editing.match" :options="matchOptions" label="判定" />
        <p class="text-xs text-muted-foreground">{{ matchHints[editing.match] }}，不分大小写和全角半角</p>
      </div>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    </div>

    <template #footer>
      <template v-if="!editing">
        <Button variant="outline" @click="open = false">关闭</Button>
        <Button :disabled="custom.length >= MAX" @click="edit()"><Plus />添加题目</Button>
      </template>
      <template v-else>
        <Button variant="outline" :disabled="busy" @click="editing = null">返回</Button>
        <Button :disabled="busy || !valid" @click="submit"><LoaderCircle v-if="busy" class="animate-spin" />保存</Button>
      </template>
    </template>
  </BaseDialog>
</template>
