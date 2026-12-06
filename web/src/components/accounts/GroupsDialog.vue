<script setup lang="ts">
import { nextTick, ref, watch } from 'vue'
import { Pencil, Trash2 } from '@lucide/vue'
import { api, type AccountGroup } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import BaseDialog from '@/components/BaseDialog.vue'
import IconAction from '@/components/IconAction.vue'

// 管理账号分组：新建、改名、删除。账号分进哪个组在账号详情或批量操作里改；Key 的可用分组在 Key 页改。
// 还有 Key 选着的分组删不掉（服务端说明是哪些 Key）；删掉的分组里的账号变成未分组。
const open = defineModel<boolean>('open', { required: true })
defineProps<{ groups: AccountGroup[] }>()
const emit = defineEmits<{ changed: [] }>()
const confirm = useConfirm()

const nameMax = 32
const newName = ref('')
const createError = ref('')
const busy = ref(false)
// 正在改名的分组和输入框里的名称。
const renaming = ref<number | null>(null)
const renameInput = ref('')
const renameError = ref('')
watch(open, (o) => {
  if (!o) return
  newName.value = ''
  createError.value = ''
  renaming.value = null
})

async function create() {
  const name = newName.value.trim()
  if (!name) return
  busy.value = true
  createError.value = ''
  try {
    await api.post('/api/admin/account-groups', { name })
    newName.value = ''
    emit('changed')
  } catch (e) {
    createError.value = (e as Error).message
  } finally {
    busy.value = false
  }
}

function startRename(g: AccountGroup) {
  renaming.value = g.id
  renameInput.value = g.name
  renameError.value = ''
  nextTick(() => document.getElementById(`group-rename-${g.id}`)?.focus())
}
async function rename(g: AccountGroup) {
  const name = renameInput.value.trim()
  if (!name || name === g.name) {
    renaming.value = null
    return
  }
  busy.value = true
  try {
    await api.put(`/api/admin/account-groups/${g.id}`, { name })
    renaming.value = null
    emit('changed')
  } catch (e) {
    renameError.value = (e as Error).message
  } finally {
    busy.value = false
  }
}

async function remove(g: AccountGroup) {
  const ok = await confirm({
    title: `删除分组 ${g.name}？`,
    description: g.accounts ? `其中 ${g.accounts} 个账号会变成未分组。` : '分组里没有账号。',
    confirmText: '删除',
    destructive: true,
  })
  if (!ok) return
  busy.value = true
  try {
    await api.del(`/api/admin/account-groups/${g.id}`)
    emit('changed')
  } catch (e) {
    toastError(`删除分组失败：${g.name}`, e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog v-model:open="open" title="分组" description="API Key 选了可用分组后，只用这些分组的账号。">
    <div class="grid min-w-0 gap-4">
      <form class="grid gap-1.5" @submit.prevent="create">
        <div class="flex gap-2">
          <Input v-model="newName" placeholder="新分组名称" aria-label="新分组名称" :maxlength="nameMax" />
          <Button type="submit" :disabled="busy || !newName.trim()">新建</Button>
        </div>
        <p v-if="createError" class="text-xs text-destructive">{{ createError }}</p>
      </form>

      <ul v-if="groups.length" class="divide-y rounded-lg border">
        <li v-for="g in groups" :key="g.id" class="flex min-h-12 items-center gap-3 py-1.5 pr-2 pl-3">
          <form v-if="renaming === g.id" class="grid min-w-0 flex-1 gap-1.5 py-1" @submit.prevent="rename(g)">
            <div class="flex gap-2">
              <Input :id="`group-rename-${g.id}`" v-model="renameInput" aria-label="分组名称" :maxlength="nameMax" class="h-8" @keydown.esc.stop="renaming = null" />
              <Button type="submit" size="sm" :disabled="busy">保存</Button>
              <Button type="button" variant="ghost" size="sm" @click="renaming = null">取消</Button>
            </div>
            <p v-if="renameError" class="text-xs text-destructive">{{ renameError }}</p>
          </form>
          <template v-else>
            <span class="min-w-0 flex-1 truncate text-sm">{{ g.name }}</span>
            <span class="shrink-0 text-xs text-muted-foreground tabular-nums">{{ g.accounts }} 个账号 · {{ g.keys }} 个 Key</span>
            <div class="flex shrink-0">
              <IconAction label="改名" :disabled="busy" @click="startRename(g)"><Pencil /></IconAction>
              <IconAction label="删除" tone="danger" :disabled="busy" @click="remove(g)"><Trash2 /></IconAction>
            </div>
          </template>
        </li>
      </ul>
      <p v-else class="py-6 text-center text-sm text-muted-foreground">还没有分组</p>
    </div>
    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
    </template>
  </BaseDialog>
</template>
