<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { api, type Account, type QuotaSetting } from '@/api/client'
import { accountLabel } from '@/lib/plan'
import { fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import BaseDialog from '@/components/BaseDialog.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 额度设置，按额度窗口设：
// - 调度上限（已用百分比）：窗口用到上限后这个窗口管的模型不再派新请求，到重置为止；
// - 重置后开窗（模型）：窗口重置后一段时间还没人用，就用这个模型发一条很短的请求让它开始计时。只对整个账号共用的窗口。
// 一个账号时列它的窗口和用量；多个账号（批量）时列它们窗口的并集，各账号设置不同的显示"不同"，没动过的不改。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ accounts: Account[] }>()
const emit = defineEmits<{ done: [] }>()

// 选择框不收空串：不开窗用 OFF，批量时各账号不同用 undefined（显示占位"不同"）。
const OFF = '__off'

interface Row {
  name: string
  // sub 是窗口下面的小字：一个账号时是已用和重置时间，批量时是有这个窗口的账号数。
  sub: string
  value: string
  initial: string
  mixed: boolean
  // canOpen 表示窗口是整个账号共用的（能开窗）；openModel 是选的开窗模型。
  canOpen: boolean
  openModel: string | undefined
  openInitial: string | undefined
}
const rows = ref<Row[]>([])
const busy = ref(false)
const error = ref('')
const single = computed(() => props.accounts.length === 1)

// models 是开窗可选的模型：这些账号目录里模型的并集，加上已经设了的（目录里可能已经没有）。
const models = computed(() => {
  const ids = new Set<string>()
  for (const a of props.accounts) {
    for (const m of a.models ?? []) ids.add(m.id)
    for (const s of Object.values(a.quota_settings ?? {})) if (s.open_model) ids.add(s.open_model)
  }
  return [...ids].sort()
})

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
    const settings = props.accounts.map((a): QuotaSetting => a.quota_settings?.[name] ?? {})
    const limits = settings.map((s) => s.limit ?? 0)
    const mixed = limits.some((l) => l !== limits[0])
    const value = mixed || !limits[0] ? '' : String(limits[0])
    const opens = settings.map((s) => s.open_model || OFF)
    const openModel = opens.every((m) => m === opens[0]) ? opens[0] : undefined
    const windows = props.accounts.flatMap((a) => (a.quota ?? []).filter((w) => w.name === name))
    // 上游已不报的窗口按能开窗算（设过开窗的才会留着），按模型分的窗口不能开窗。
    const canOpen = windows.length === 0 || windows.some((w) => !w.models?.length)
    let sub = ''
    if (single.value) {
      const w = windows[0]
      sub = w ? [used(w.remaining), w.reset_at ? `${fmtTime(w.reset_at)} 重置` : ''].filter(Boolean).join(' · ') : '上游已不报这个窗口'
    } else {
      sub = `${props.accounts.filter((a) => a.quota?.some((w) => w.name === name)).length} 个账号有这个窗口`
    }
    return { name, sub, value, initial: value, mixed, canOpen, openModel, openInitial: openModel }
  })
})

async function save() {
  error.value = ''
  const quota: Record<string, { limit?: number; open_model?: string }> = {}
  for (const r of rows.value) {
    const patch: { limit?: number; open_model?: string } = {}
    const s = r.value.trim()
    if (s !== r.initial) {
      const n = s === '' ? 0 : Number(s)
      if (!Number.isInteger(n) || n < 0 || n > 100) {
        error.value = `${r.name} 的调度上限填 1～100 的整数，留空表示不限`
        return
      }
      patch.limit = n
    }
    if (r.openModel !== undefined && r.openModel !== r.openInitial) patch.open_model = r.openModel === OFF ? '' : r.openModel
    if (Object.keys(patch).length) quota[r.name] = patch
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
    description="用到调度上限后暂停派发；重置后没人用时自动开窗。"
    size="lg"
  >
    <div v-if="rows.length" class="grid min-w-0 gap-4">
      <div class="flex items-center gap-3 text-xs text-muted-foreground">
        <span class="min-w-0 flex-1">额度窗口</span>
        <span class="inline-flex w-28 shrink-0 items-center sm:w-36">
          重置后开窗
          <InfoPopover label="重置后开窗">
            <p>额度窗口从第一次使用开始计时。窗口重置 5 分钟后还没人用，就用选的模型发一条很短的请求，让下一轮早点开始、早点重置。</p>
            <p>只对整个账号共用的窗口；额度用完或到了调度上限时不开。开窗请求不记进用量，结果在运维页的后台任务里看。</p>
          </InfoPopover>
        </span>
        <span class="w-20 shrink-0 text-right sm:w-24">调度上限</span>
      </div>
      <div v-for="r in rows" :key="r.name" class="flex items-center gap-3">
        <div class="min-w-0 flex-1">
          <div class="truncate text-sm" :title="r.name">{{ r.name }}</div>
          <div class="text-xs text-muted-foreground tabular-nums">{{ r.sub }}</div>
        </div>
        <Select v-if="r.canOpen" v-model="r.openModel">
          <SelectTrigger size="sm" class="w-28 shrink-0 sm:w-36" :aria-label="`${r.name}的重置后开窗`">
            <SelectValue placeholder="不同" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem :value="OFF">不开窗</SelectItem>
            <SelectItem v-for="m in models" :key="m" :value="m">{{ m }}</SelectItem>
          </SelectContent>
        </Select>
        <span v-else class="w-28 shrink-0 text-xs text-muted-foreground sm:w-36">按模型分的窗口不开窗</span>
        <div class="flex w-20 shrink-0 items-center justify-end gap-2 sm:w-24">
          <Input
            v-model="r.value"
            :placeholder="r.mixed ? '不同' : '不限'"
            :aria-label="`${r.name}的调度上限`"
            class="h-8 w-14 text-right tabular-nums sm:w-16"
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
