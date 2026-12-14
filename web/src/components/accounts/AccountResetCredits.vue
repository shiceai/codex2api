<script lang="ts">
// pendingKeys 是结果没确认（超时、断线）的使用请求的幂等键，按"账号/卡"记，弹窗关了再开也在：再用这张卡时沿用，
// 上游按同一个请求处理，不会多扣。
const pendingKeys = new Map<string, string>()
</script>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { LoaderCircle, RefreshCw } from '@lucide/vue'
import { api, type Account, type ResetCredit, type ResetCreditList, type ResetOutcome } from '@/api/client'
import { cn, fmtTime } from '@/lib/utils'
import { accountLabel } from '@/lib/plan'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import DotBadge from '@/components/DotBadge.vue'
import IconAction from '@/components/IconAction.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 额度弹窗里的额度重置卡：上游发给账号的卡，用一张把账号的额度重置。有可用的卡时向上游查明细（每张卡的名称、
// 到期时间），列出可用和使用中的卡，可用的能直接使用；没有可用的卡时不查，刷新按钮手动再查。用完、刷新后张数和
// 列表上的不一样时触发 changed，由账号页刷新列表（额度窗口、张数跟着更新）。
const props = defineProps<{ account: Account }>()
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
    if (props.account.id === id) list.value = res
  } catch (e) {
    if (props.account.id === id) error.value = (e as Error).message
  } finally {
    loading.value = false
  }
}

// 换账号时清空；可用张数和查到的不一样时（同步过、刚打开）重新查。
watch(
  () => [props.account.id, props.account.reset_credits] as const,
  ([id, n], old) => {
    if (old?.[0] !== id) {
      list.value = null
      error.value = ''
    }
    if (n && list.value?.available !== n) void load(id)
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
      <IconAction label="刷新" size="xs" class="ml-auto" :disabled="loading || !!using" @click="refresh">
        <RefreshCw :class="loading && 'animate-spin'" />
      </IconAction>
    </div>
    <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    <p v-else-if="!credits.length && (list || !account.reset_credits)" class="rounded-lg border px-4 py-3 text-sm text-muted-foreground">
      没有可用的重置卡
    </p>
    <div v-else-if="!list" class="h-14 rounded-lg border" />
    <ul v-else :class="cn('divide-y rounded-lg border text-sm transition-opacity duration-200', loading && 'opacity-60')">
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
