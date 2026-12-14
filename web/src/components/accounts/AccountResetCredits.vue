<script lang="ts">
// pendingKeys 是结果没确认（超时、断线）的使用请求的幂等键，按"账号/卡"记，弹窗关了再开也在：再用这张卡时沿用，
// 上游按同一个请求处理，不会多扣。
const pendingKeys = new Map<string, string>()
// lists 是各账号上次查到的卡：弹窗再打开时先显示它，同时在后台再查，不用等上游。
const lists = new Map<number, ResetCreditList>()
</script>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { ChevronDown, LoaderCircle, RefreshCw } from '@lucide/vue'
import { api, type Account, type AutoReset, type ResetCredit, type ResetCreditList, type ResetOutcome } from '@/api/client'
import { fmtTime } from '@/lib/utils'
import { accountLabel } from '@/lib/plan'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverDescription, PopoverHeader, PopoverTitle, PopoverTrigger } from '@/components/ui/popover'
import { Skeleton } from '@/components/ui/skeleton'
import DotBadge from '@/components/DotBadge.vue'
import IconAction from '@/components/IconAction.vue'
import InfoPopover from '@/components/InfoPopover.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'

// 额度弹窗里的额度重置卡：上游发给账号的卡，用一张把账号的额度重置。有可用的卡时向上游查明细（每张卡的名称、
// 到期时间），列出可用和使用中的卡，可用的能直接使用；没有可用的卡时不查，刷新按钮手动再查。第一次查的时候按张数
// 画同样高的占位行，查到后弹窗高度不变（弹窗居中，高度一变整个弹窗会跳）。用完、刷新后张数和列表上的不一样时
// 触发 changed，由账号页刷新列表（额度窗口、张数跟着更新）。
// 标题行右边的"自动使用：开/关"写这个账号实际生效的自动使用，点开浮层改（跟随全局、开、关），切换即保存；autoGlobal 是
// 全局开关。
const props = defineProps<{ account: Account; autoGlobal: boolean }>()
const emit = defineEmits<{ changed: [] }>()
const confirm = useConfirm()

const list = ref<ResetCreditList | null>(null)
const loading = ref(false)
const error = ref('')
// using 是正在使用的卡。
const using = ref('')

async function load(id: number) {
  loading.value = true
  error.value = ''
  try {
    const res = await api.get<ResetCreditList>(`/api/admin/accounts/${id}/reset-credits`)
    lists.set(id, res)
    if (props.account.id === id) list.value = res
  } catch (e) {
    if (props.account.id === id) error.value = (e as Error).message
  } finally {
    loading.value = false
  }
}

// 打开（换账号）时先显示上次查到的，有卡就再查一次；之后可用张数和查到的不一样时（同步过、别处用过）重新查。
watch(
  () => [props.account.id, props.account.reset_credits ?? 0] as const,
  ([id, n], old) => {
    const opened = old?.[0] !== id
    if (opened) {
      list.value = lists.get(id) ?? null
      error.value = ''
    }
    if (list.value ? opened || list.value.available !== n : n > 0) void load(id)
  },
  { immediate: true },
)

// refresh 手动向上游再查一次；查到的张数后端会存下，和列表上的不一样时让账号页刷新。
async function refresh() {
  const id = props.account.id
  await load(id)
  if (list.value && props.account.id === id && list.value.available !== (props.account.reset_credits ?? 0)) emit('changed')
}

const available = computed(() => list.value?.available ?? props.account.reset_credits ?? 0)
// 可用的在前、按到期时间先后（不过期的排后），再是使用中的；已用掉的不列。
const credits = computed(() =>
  (list.value?.credits ?? [])
    .filter((c) => c.status !== 'redeemed')
    .sort(
      (a, b) =>
        Number(a.status !== 'available') - Number(b.status !== 'available') || (a.expires_at || Infinity) - (b.expires_at || Infinity),
    ),
)
// soon：3 天内到期的可用卡，到期时间标橙。
const soon = (c: ResetCredit) => c.status === 'available' && c.expires_at > 0 && c.expires_at - Date.now() < 3 * 86400_000
const nameOf = (c: ResetCredit) => c.title || '额度重置卡'

// 自动使用：分段控件不收空串，跟随全局在界面上用 follow。保存时先改界面，失败再改回来。
type AutoChoice = 'follow' | 'on' | 'off'
const autoOptions: { value: AutoChoice; label: string }[] = [
  { value: 'follow', label: '跟随全局' },
  { value: 'on', label: '开' },
  { value: 'off', label: '关' },
]
const autoSaved = computed<AutoChoice>(() => props.account.auto_reset_credits || 'follow')
const autoChoice = ref<AutoChoice>(autoSaved.value)
watch(autoSaved, (v) => (autoChoice.value = v))
// autoOn 是实际生效的开关，autoHint 说明它从哪来。
const autoOn = computed(() => (autoChoice.value === 'follow' ? props.autoGlobal : autoChoice.value === 'on'))
const autoHint = computed(() => {
  switch (autoChoice.value) {
    case 'on':
      return '这个账号单独开着'
    case 'off':
      return '这个账号单独关了，只能手动使用'
    default:
      return `跟随全局，全局现在${props.autoGlobal ? '开' : '关'}着`
  }
})
async function saveAuto(v: AutoChoice) {
  autoChoice.value = v
  const value: AutoReset = v === 'follow' ? '' : v
  try {
    await api.put(`/api/admin/accounts/${props.account.id}/settings`, { auto_reset_credits: value })
    emit('changed')
  } catch (e) {
    autoChoice.value = autoSaved.value
    toastError(`${accountLabel(props.account)} 设置自动使用重置卡失败`, e)
  }
}

// newKey 生成幂等键（UUID v4）。管理端可能经 HTTP 打开（不是安全上下文，没有 crypto.randomUUID），用 getRandomValues。
function newKey(): string {
  const b = crypto.getRandomValues(new Uint8Array(16))
  b[6] = (b[6]! & 0x0f) | 0x40
  b[8] = (b[8]! & 0x3f) | 0x80
  const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`
}

async function use(c: ResetCredit) {
  const label = accountLabel(props.account)
  const ok = await confirm({
    title: '使用重置卡',
    description: `用掉「${nameOf(c)}」，重置 ${label} 的额度。用掉后不能撤回。`,
    confirmText: '使用',
  })
  if (!ok) return
  const id = props.account.id
  const slot = `${id}/${c.id}`
  const key = pendingKeys.get(slot) ?? newKey()
  pendingKeys.set(slot, key)
  using.value = c.id
  try {
    const res = await api.post<{ outcome: ResetOutcome }>(`/api/admin/accounts/${id}/reset-credits/use`, { key, credit_id: c.id })
    pendingKeys.delete(slot)
    switch (res.outcome) {
      case 'reset':
        toast.success(`已重置 ${label} 的额度`)
        break
      case 'already_redeemed':
        toast.success(`${label} 的这张重置卡已用过`, { description: '额度已刷新' })
        break
      case 'nothing_to_reset':
        toast.warning(`${label} 的额度还没用掉`, { description: '不用重置，卡没有扣' })
        break
      default:
        toast.error(`${label} 的这张重置卡已不能用`)
    }
    // 先查完卡再刷新列表：列表带回的张数和查到的一样，不用再查一次。
    await load(id)
    emit('changed')
  } catch (e) {
    toastError(`${label} 使用重置卡失败`, e)
  } finally {
    using.value = ''
  }
}
</script>

<template>
  <section class="space-y-2">
    <div class="flex items-center gap-2">
      <h3 class="inline-flex items-center gap-0.5 text-sm font-semibold">
        重置卡
        <InfoPopover label="重置卡">
          <p>上游发给账号的卡，用掉一张，账号用过的额度窗口重新补满。</p>
          <p>有效期由上游决定，过期作废。</p>
        </InfoPopover>
      </h3>
      <DotBadge :tone="available ? 'success' : 'muted'" class="tabular-nums">可用 {{ available }} 张</DotBadge>
      <Popover>
        <PopoverTrigger as-child>
          <Button variant="ghost" size="xs" :class="['ml-auto', !autoOn && 'text-muted-foreground']">
            自动使用：{{ autoOn ? '开' : '关' }}<ChevronDown />
          </Button>
        </PopoverTrigger>
        <PopoverContent align="end" class="w-72 gap-3">
          <PopoverHeader>
            <PopoverTitle>自动使用重置卡</PopoverTitle>
            <PopoverDescription>长周期额度用完或卡快到期时，自动用最早到期的一张</PopoverDescription>
          </PopoverHeader>
          <SegmentedControl :model-value="autoChoice" :options="autoOptions" label="自动使用" hide-label @update:model-value="saveAuto" />
          <p class="text-xs text-muted-foreground">{{ autoHint }}。阈值在"设置 → 账号调度 → 重置卡"里改。</p>
        </PopoverContent>
      </Popover>
      <IconAction label="刷新" size="xs" :disabled="loading || !!using" @click="refresh">
        <RefreshCw :class="loading && 'animate-spin'" />
      </IconAction>
    </div>
    <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    <p v-if="!credits.length && (list || !account.reset_credits)" class="rounded-lg border px-4 py-3 text-sm text-muted-foreground">
      没有可用的重置卡
    </p>
    <!-- 还没查到时按张数画占位行，行高和下面的卡行一样（两行字 20px + 2px + 16px，按钮不超过它） -->
    <ul v-else-if="!list && !error" class="divide-y rounded-lg border text-sm" aria-hidden="true">
      <li v-for="i in account.reset_credits ?? 0" :key="i" class="flex items-center gap-3 px-4 py-2.5">
        <div class="flex-1 space-y-0.5">
          <div class="flex h-5 items-center"><Skeleton class="h-3.5 w-36" /></div>
          <div class="flex h-4 items-center"><Skeleton class="h-3 w-28" /></div>
        </div>
        <Skeleton class="h-8 w-14 shrink-0" />
      </li>
    </ul>
    <ul v-else-if="list" class="divide-y rounded-lg border text-sm">
      <li v-for="c in credits" :key="c.id" class="flex items-center gap-3 px-4 py-2.5">
        <div class="min-w-0 flex-1 space-y-0.5">
          <div class="flex min-w-0 items-center gap-2">
            <span class="truncate" :title="c.description || undefined">{{ nameOf(c) }}</span>
            <DotBadge v-if="c.status !== 'available'" tone="warning" class="shrink-0">使用中</DotBadge>
          </div>
          <p class="text-xs text-muted-foreground tabular-nums">
            <span v-if="c.expires_at" :class="soon(c) && 'text-amber-600 dark:text-amber-400'">{{ fmtTime(c.expires_at) }} 到期</span>
            <template v-else>不过期</template>
          </p>
        </div>
        <Button v-if="c.status === 'available'" variant="outline" size="sm" class="shrink-0" :disabled="!!using" @click="use(c)">
          <LoaderCircle v-if="using === c.id" class="animate-spin" />使用
        </Button>
      </li>
    </ul>
  </section>
</template>
