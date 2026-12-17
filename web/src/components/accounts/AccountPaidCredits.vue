<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, type Account } from '@/api/client'
import { accountLabel } from '@/lib/plan'
import { creditsBadge } from '@/lib/quota'
import { toastError } from '@/lib/toast'
import { Switch } from '@/components/ui/switch'
import DotBadge from '@/components/DotBadge.vue'
import InfoPopover from '@/components/InfoPopover.vue'

// 额度弹窗里的付费点数（上游报了点数的账号才有）：余额，和点数续用的开关（切换即保存）。打开时后端马上向上游查一次
// 点数，保存后触发 changed，由账号页刷新列表（余额、状态跟着更新）。
const props = defineProps<{ account: Account }>()
const emit = defineEmits<{ changed: [] }>()

const badge = computed(() => creditsBadge(props.account.credits))

// 保存时先改界面，失败再改回来。
const on = ref(props.account.use_credits)
watch(
  () => props.account.use_credits,
  (v) => (on.value = v),
)
const saving = ref(false)
async function save(v: boolean) {
  on.value = v
  saving.value = true
  try {
    await api.put(`/api/admin/accounts/${props.account.id}/settings`, { use_credits: v })
    emit('changed')
  } catch (e) {
    on.value = props.account.use_credits
    toastError(`${accountLabel(props.account)} ${v ? '打开' : '关闭'}点数续用失败`, e)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <section class="space-y-2">
    <div class="flex items-center gap-2">
      <h3 class="inline-flex items-center gap-0.5 text-sm font-semibold">
        点数
        <InfoPopover label="点数">
          <p>账号另外买的点数。套餐额度用完后，上游会改扣点数接着处理请求。</p>
          <p>没开点数续用时，套餐额度用完的账号到重置为止不再派请求，不会扣点数；开了以后点数能用就接着派，排在其他账号后面。</p>
          <p>余额随额度刷新和请求更新，可能稍有滞后。</p>
        </InfoPopover>
      </h3>
      <DotBadge :tone="badge.tone" class="tabular-nums" :title="account.credits?.balance || undefined">{{ badge.text }}</DotBadge>
      <label class="ml-auto inline-flex cursor-pointer items-center gap-2 text-sm">
        点数续用
        <Switch :model-value="on" :disabled="saving" @update:model-value="save" />
      </label>
    </div>
    <p class="text-xs text-muted-foreground">套餐额度用完后扣点数接着用，会花钱</p>
    <p v-if="account.on_credits" class="text-xs text-amber-600 dark:text-amber-400">套餐额度已用完，正在扣点数</p>
  </section>
</template>
