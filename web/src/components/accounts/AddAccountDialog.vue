<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Circle, CircleCheck, CircleX, FileUp, LoaderCircle } from '@lucide/vue'
import { api, type ImportResult, type Proxy } from '@/api/client'
import { modelCount } from '@/lib/models'
import { accountLabel } from '@/lib/plan'
import { choiceOf, freeProxies } from '@/lib/proxy'
import ProxyChoiceSelect from '@/components/proxies/ProxyChoiceSelect.vue'
import { cn } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import BaseDialog from '@/components/BaseDialog.vue'

// 添加账号：粘贴 Kiro API Key（每行一个），或把存着 Key 的文本文件拖进来，逐个导入。导入时先查额度和模型目录确认
// Key 能用；同一个 Key 导入过的重新同步。每添加成功一个就通知列表刷新。
const open = defineModel<boolean>('open', { required: true })
const emit = defineEmits<{ added: [] }>()
const props = defineProps<{ proxies: Proxy[] }>()

// 新账号绑定的代理：有空闲代理时默认自动分配，否则直连。导入时的第一个请求就经它出网。
const proxyChoice = ref('none')
watch(open, (o) => {
  if (o) proxyChoice.value = freeProxies(props.proxies) ? 'auto' : 'none'
  if (!o && !importing.value) items.value = []
})

function outcome(res: ImportResult): string {
  if (res.created) return '已添加'
  return res.reenabled ? '已导入过，重新同步并启用' : '已导入过，重新同步'
}

interface Item {
  label: string
  key: string
  state: 'pending' | 'running' | 'ok' | 'error'
  status: string
  detail: string
}
const keysText = ref('')
const keysPlaceholder = 'ksk_…（每行一个）'
const inputError = ref('')
// fileNote 是读取文件的结果（读了几个文件、共几个 Key），fileInput 是隐藏的文件选择框，dragging 是文件正拖在输入框上。
const fileNote = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const dragging = ref(false)
const items = ref<Item[]>([])
const importing = ref(false)
const doneCount = computed(() => items.value.filter((i) => i.state === 'ok' || i.state === 'error').length)

// keysOf 取文本里的 Key：每行一个，去掉空行和 # 开头的注释，去重。
function keysOf(text: string): string[] {
  const seen = new Set<string>()
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((k) => k && !k.startsWith('#') && !seen.has(k) && seen.add(k))
}

// maskKey 是列表里显示的打码 Key：前 8 位和后 4 位（和后端 kiro.MaskKey 一致）。
function maskKey(key: string): string {
  return key.length <= 12 ? '*'.repeat(key.length) : `${key.slice(0, 8)}…${key.slice(-4)}`
}

// readFiles 读文本文件（每行一个 Key），和输入框里已有的合并去重，由使用者确认后点导入。只在浏览器里读，不上传文件。
async function readFiles(files: File[]) {
  if (!files.length || importing.value) return
  inputError.value = ''
  fileNote.value = ''
  const read: string[] = []
  const failed: string[] = []
  for (const file of files) {
    try {
      const keys = keysOf(await file.text())
      if (!keys.length) throw new Error('没有 Key')
      read.push(...keys)
    } catch (e) {
      failed.push(`${file.name}（${(e as Error).message}）`)
    }
  }
  if (read.length) {
    const all = keysOf([keysText.value, ...read].join('\n'))
    keysText.value = all.join('\n')
    fileNote.value = `已读取 ${files.length - failed.length} 个文件，共 ${read.length} 个 Key`
  }
  if (failed.length) inputError.value = `读不了：${failed.join('、')}`
}
function onPick(e: Event) {
  const input = e.target as HTMLInputElement
  readFiles([...(input.files ?? [])])
  input.value = '' // 同一个文件可以再选一次
}
function onDrop(e: DragEvent) {
  dragging.value = false
  readFiles([...(e.dataTransfer?.files ?? [])])
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

// 逐个导入，间隔 2 秒，不一起打到上游。
async function runImport() {
  inputError.value = ''
  fileNote.value = ''
  const keys = keysOf(keysText.value)
  if (!keys.length) {
    inputError.value = '没有可导入的 Key'
    return
  }
  items.value = keys.map((key) => ({ label: maskKey(key), key, state: 'pending', status: '等待', detail: '' }))
  importing.value = true
  keysText.value = ''
  for (const [i, it] of items.value.entries()) {
    if (i > 0) await sleep(2000)
    it.state = 'running'
    it.status = '导入中'
    try {
      const res = await api.post<ImportResult>('/api/admin/accounts/import', { api_key: it.key, proxy: choiceOf(proxyChoice.value) })
      it.state = 'ok'
      it.label = accountLabel(res.account)
      it.status = outcome(res)
      it.detail = `${res.account.subscription?.title || '套餐未知'} · ${modelCount(res.account.models)} 个模型`
      emit('added')
    } catch (e) {
      it.state = 'error'
      it.status = '失败'
      it.detail = (e as Error).message
    }
    it.key = '' // 导入完不再留着明文
  }
  importing.value = false
}
</script>

<template>
  <BaseDialog v-model:open="open" title="添加账号" description="导入 Kiro API Key，先查额度和模型确认能用；导入过的 Key 重新同步。" size="lg">
    <div class="grid min-w-0 gap-2">
      <Label for="add-proxy">代理</Label>
      <ProxyChoiceSelect id="add-proxy" v-model="proxyChoice" :proxies="proxies" allow-auto :disabled="importing" />
      <p class="text-xs text-muted-foreground">新账号从导入这一步起所有请求都经这个代理；导入过的 Key 保留原来的代理。</p>
    </div>

    <div class="min-w-0 space-y-2">
      <div class="flex items-center justify-between gap-2">
        <Label for="import-keys">API Key</Label>
        <Button variant="outline" size="xs" :disabled="importing" @click="fileInput?.click()"><FileUp />选择文件</Button>
        <input ref="fileInput" type="file" multiple accept=".txt,text/plain" class="hidden" @change="onPick" />
      </div>
      <!-- 随内容长高，从约 6 行到约 16 行，再多在框内滚动。文本文件也可以直接拖进来 -->
      <Textarea
        id="import-keys"
        v-model="keysText"
        :disabled="importing"
        spellcheck="false"
        autocomplete="off"
        :class="cn('max-h-72 min-h-28 overflow-y-auto font-mono text-xs break-all', dragging && 'border-ring ring-3 ring-ring/50')"
        :placeholder="keysPlaceholder"
        @dragover.prevent="dragging = !importing"
        @dragleave="dragging = false"
        @drop.prevent="onDrop"
      />
      <p class="text-xs text-muted-foreground">每行一个，文本文件可直接拖进来。</p>
      <p v-if="fileNote" class="text-xs text-muted-foreground">{{ fileNote }}</p>
      <p v-if="inputError" class="text-sm text-destructive">{{ inputError }}</p>
      <ul v-if="items.length" class="divide-y rounded-md border text-sm" aria-live="polite">
        <li v-for="(it, i) in items" :key="i" class="flex gap-2 px-3 py-2">
          <LoaderCircle v-if="it.state === 'running'" class="mt-0.5 size-4 shrink-0 animate-spin text-muted-foreground" />
          <CircleCheck v-else-if="it.state === 'ok'" class="mt-0.5 size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
          <CircleX v-else-if="it.state === 'error'" class="mt-0.5 size-4 shrink-0 text-destructive" />
          <Circle v-else class="mt-0.5 size-4 shrink-0 text-muted-foreground/50" />
          <div class="min-w-0 flex-1">
            <div class="flex items-baseline justify-between gap-3">
              <span class="truncate">{{ it.label }}</span>
              <span :class="['shrink-0 text-xs', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">{{ it.status }}</span>
            </div>
            <p v-if="it.detail" :class="['text-xs wrap-anywhere', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">
              {{ it.detail }}
            </p>
          </div>
        </li>
      </ul>
    </div>

    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
      <Button :disabled="importing || !keysText.trim()" @click="runImport">
        {{ importing ? `导入中 ${doneCount}/${items.length}` : '导入' }}
      </Button>
    </template>
  </BaseDialog>
</template>
