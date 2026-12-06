<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { Pencil, Trash2 } from '@lucide/vue'
import { api, type Account } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import BaseDialog from '@/components/BaseDialog.vue'
import IconAction from '@/components/IconAction.vue'

// 管理账号标签：列出所有账号上的标签和各自的账号数，统一改名（改成已有的标签时合并）、从所有账号删除。标签在账号上
// 直接添加，没有账号用时自动消失，所以这里不新建。点账号数按这个标签筛选账号列表。标签不分大小写。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ accounts: Account[] }>()
// renamed、removed：列表要刷新，账号页正按这个标签筛选时跟着改；filter：按这个标签筛选。
const emit = defineEmits<{ renamed: [from: string, to: string]; removed: [tag: string]; filter: [tag: string] }>()
const confirm = useConfirm()

// 和服务端 tagMax 一致。
const nameMax = 20

// 所有标签（同一标签取先出现的写法）和带它的账号数，按名称排。
const tags = computed(() => {
  const seen = new Map<string, { name: string; accounts: number }>()
  for (const a of props.accounts) {
    for (const t of a.tags ?? []) {
      const key = t.toLowerCase()
      const item = seen.get(key) ?? seen.set(key, { name: t, accounts: 0 }).get(key)!
      item.accounts++
    }
  }
  return [...seen.values()].sort((x, y) => x.name.localeCompare(y.name, 'zh-CN'))
})

const busy = ref(false)
// 正在改名的标签和输入框里的名称。
const renaming = ref('')
const renameInput = ref('')
const renameError = ref('')
watch(open, (o) => o && (renaming.value = ''))

function startRename(name: string) {
  renaming.value = name
  renameInput.value = name
  renameError.value = ''
  nextTick(() => document.getElementById('tag-rename-input')?.focus())
}
async function rename(t: { name: string; accounts: number }) {
  const to = renameInput.value.trim()
  if (!to || to === t.name) {
    renaming.value = ''
    return
  }
  // 改成另一个已有的标签：两个合并，合并后分不开，先确认。
  const target = tags.value.find((x) => x.name.toLowerCase() === to.toLowerCase() && x.name.toLowerCase() !== t.name.toLowerCase())
  if (target) {
    const ok = await confirm({
      title: `合并到标签 ${target.name}？`,
      description: `带 ${t.name} 的 ${t.accounts} 个账号改成 ${target.name}，两个都有的只留一个。合并后分不开。`,
      confirmText: '合并',
    })
    if (!ok) return
  }
  busy.value = true
  try {
    await api.post('/api/admin/account-tags/rename', { from: t.name, to: target?.name ?? to })
    renaming.value = ''
    emit('renamed', t.name, target?.name ?? to)
  } catch (e) {
    renameError.value = (e as Error).message
  } finally {
    busy.value = false
  }
}

async function remove(t: { name: string; accounts: number }) {
  const ok = await confirm({
    title: `删除标签 ${t.name}？`,
    description: `从 ${t.accounts} 个账号上去掉这个标签。`,
    confirmText: '删除',
    destructive: true,
  })
  if (!ok) return
  busy.value = true
  try {
    await api.post('/api/admin/account-tags/delete', { tag: t.name })
    emit('removed', t.name)
  } catch (e) {
    toastError(`删除标签失败：${t.name}`, e)
  } finally {
    busy.value = false
  }
}

function filter(name: string) {
  open.value = false
  emit('filter', name)
}
</script>

<template>
  <BaseDialog v-model:open="open" title="标签" description="标签在账号上添加，这里统一改名或删除。">
    <ul v-if="tags.length" class="divide-y rounded-lg border">
      <li v-for="t in tags" :key="t.name" class="flex min-h-12 items-center gap-3 py-1.5 pr-2 pl-3">
        <form v-if="renaming === t.name" class="grid min-w-0 flex-1 gap-1.5 py-1" @submit.prevent="rename(t)">
          <div class="flex gap-2">
            <Input id="tag-rename-input" v-model="renameInput" aria-label="标签名称" :maxlength="nameMax" class="h-8" @keydown.esc.stop="renaming = ''" />
            <Button type="submit" size="sm" :disabled="busy">保存</Button>
            <Button type="button" variant="ghost" size="sm" @click="renaming = ''">取消</Button>
          </div>
          <p v-if="renameError" class="text-xs text-destructive">{{ renameError }}</p>
        </form>
        <template v-else>
          <span class="min-w-0 flex-1 truncate text-sm">{{ t.name }}</span>
          <button
            type="button"
            class="shrink-0 cursor-pointer rounded-sm text-xs text-muted-foreground tabular-nums underline-offset-4 outline-none hover:text-foreground hover:underline focus-visible:ring-2 focus-visible:ring-ring/50"
            title="只看带这个标签的账号"
            @click="filter(t.name)"
          >
            {{ t.accounts }} 个账号
          </button>
          <div class="flex shrink-0">
            <IconAction label="改名" :disabled="busy" @click="startRename(t.name)"><Pencil /></IconAction>
            <IconAction label="删除" tone="danger" :disabled="busy" @click="remove(t)"><Trash2 /></IconAction>
          </div>
        </template>
      </li>
    </ul>
    <p v-else class="py-6 text-center text-sm text-muted-foreground">还没有标签，在账号上添加</p>
    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
    </template>
  </BaseDialog>
</template>
