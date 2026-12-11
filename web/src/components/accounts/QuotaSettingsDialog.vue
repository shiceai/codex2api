<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { api, type Account } from '@/api/client'
import { accountLabel } from '@/lib/plan'
import { fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import BaseDialog from '@/components/BaseDialog.vue'

// 额度设置：按额度窗口设调度上限（已用百分比），窗口用到上限后这个窗口管的模型不再派新请求，到重置为止。
// 一个账号时列它的窗口和用量；多个账号（批量）时列它们窗口的并集，各账号设置不同的窗口显示"不同"，没动过的窗口不改。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ accounts: Account[] }>()
const emit = defineEmits<{ done: [] }>()

interface Row {
  name: string
  // sub 是窗口下面的小字：一个账号时是已用和重置时间，批量时是有这个窗口的账号数。
  sub: string
  value: string
  initial: string
  mixed: boolean
}
const rows = ref<Row[]>([])
const busy = ref(false)
const error = ref('')
const single = computed(() => props.accounts.length === 1)

const used = (remaining: number) => `已用 ${Math.min(100, Math.ceil((1 - remaining) * 100))}%`

watch(open, (o) => {
  if (!o) return
  error.value = ''
  const names: string[] = []
  for (const a of props.accounts) {
    for (const n of [...(a.quota ?? []).map((w) => w.name), ...Object.keys(a.quota_settings ?? {})]) {
      if (!names.includes(n)) names.push(n)
    }
  }
  rows.value = names.map((name) => {
    const limits = props.accounts.map((a) => a.quota_settings?.[name]?.limit ?? 0)
    const mixed = limits.some((l) => l !== limits[0])
    const value = mixed || !limits[0] ? '' : String(limits[0])
    let sub = ''
    if (single.value) {
      const w = props.accounts[0].quota?.find((x) => x.name === name)
      sub = w ? [used(w.remaining), w.reset_at ? `${fmtTime(w.reset_at)} 重置` : ''].filter(Boolean).join(' · ') : '上游已不报这个窗口'
    } else {
      sub = `${props.accounts.filter((a) => a.quota?.some((w) => w.name === name)).length} 个账号有这个窗口`
    }
    return { name, sub, value, initial: value, mixed }
  })
})

async function save() {
  error.value = ''
  const quota: Record<string, { limit: number }> = {}
  for (const r of rows.value) {
    if (r.value.trim() === r.initial) continue
    const s = r.value.trim()
    const n = s === '' ? 0 : Number(s)
    if (!Number.isInteger(n) || n < 0 || n > 100) {
      error.value = `${r.name} 的调度上限填 1～100 的整数，留空表示不限`
      return
    }
    quota[r.name] = { limit: n }
  }
  if (!Object.keys(quota).length) {
    open.value = false
    return
  }
  busy.value = true
  try {
    const ids = props.accounts.map((a) => a.id)
    await api.post('/api/admin/accounts/batch', { action: 'set_quota', ids, quota })
    toast.success(single.value ? `已保存 ${accountLabel(props.accounts[0])} 的额度设置` : `已保存 ${ids.length} 个账号的额度设置`)
    emit('done')
    open.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog
    v-model:open="open"
    :title="single ? `额度设置 · ${accountLabel(accounts[0])}` : `给 ${accounts.length} 个账号设置额度`"
    description="窗口用到调度上限后不再派新请求，到重置为止。"
  >
    <div v-if="rows.length" class="grid min-w-0 gap-4">
      <div class="flex items-center justify-between gap-4 text-xs text-muted-foreground">
        <span>额度窗口</span>
        <span>调度上限</span>
      </div>
      <div v-for="r in rows" :key="r.name" class="flex items-center justify-between gap-4">
        <div class="min-w-0">
          <div class="truncate text-sm" :title="r.name">{{ r.name }}</div>
          <div class="text-xs text-muted-foreground tabular-nums">{{ r.sub }}</div>
        </div>
        <div class="flex shrink-0 items-center gap-2">
          <Input
            v-model="r.value"
            :placeholder="r.mixed ? '不同' : '不限'"
            :aria-label="`${r.name}的调度上限`"
            class="h-8 w-20 text-right tabular-nums"
            inputmode="numeric"
            autocomplete="off"
          />
          <span class="text-sm text-muted-foreground">%</span>
        </div>
      </div>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    </div>
    <p v-else class="text-sm text-muted-foreground">还没查到额度，同步后再设置。</p>
    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button v-if="rows.length" :disabled="busy" @click="save">保存</Button>
    </template>
  </BaseDialog>
</template>
