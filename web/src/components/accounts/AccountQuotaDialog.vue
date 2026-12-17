<script setup lang="ts">
import { ref, watch } from 'vue'
import type { Account } from '@/api/client'
import { fmtAgo, fmtTime } from '@/lib/utils'
import { forecastable, quotaStale } from '@/lib/quota'
import { cachedForecast, loadForecast } from '@/lib/forecast'
import { accountLabel } from '@/lib/plan'
import { Button } from '@/components/ui/button'
import BaseDialog from '@/components/BaseDialog.vue'
import QuotaWindowList from '@/components/QuotaWindowList.vue'
import AccountQuotaForecast from './AccountQuotaForecast.vue'
import AccountPaidCredits from './AccountPaidCredits.vue'
import AccountResetCredits from './AccountResetCredits.vue'

// 账号的额度：额度窗口，有每周或更长的额度窗口时同一个框里分隔线下面是容量预测；上游报了付费点数时下面是点数和
// 点数续用的开关；上游有额度重置卡（查到过张数）时再下面是重置卡，在这里使用。账号列表点额度、重置卡张数，账号详情里的"重置卡"打开；account 为空时关闭。用了卡、改了点数续用触发
// changed，由账号页刷新列表（窗口跟着更新）；底部"额度设置"触发 settings，由账号页在上面叠开额度设置弹窗。
const account = defineModel<Account | null>('account', { required: true })
// resetCreditAuto 是自动使用重置卡的全局开关。
defineProps<{ lowQuota: number; quotaRefresh: number; resetCreditAuto: boolean }>()
const emit = defineEmits<{ changed: []; settings: [] }>()

// forecastWait 是打开前最多等容量预测多久：等到了第一次显示就是最终高度（弹窗居中，高度一变整个弹窗会跳），
// 超过了先打开、显示占位。
const forecastWait = 300

// 关闭时保留最后显示的账号，淡出动画里不变空。
const shown = ref<Account | null>(null)
const open = ref(false)
watch(
  account,
  (a) => {
    if (!a) {
      open.value = false
      return
    }
    shown.value = a
    if (open.value || !forecastable(a.quota) || cachedForecast(a.id)) {
      open.value = true
      return
    }
    const id = a.id
    const wait = new Promise((r) => setTimeout(r, forecastWait))
    void Promise.race([loadForecast(id).catch(() => {}), wait]).then(() => {
      if (account.value?.id === id) open.value = true
    })
  },
  { immediate: true },
)
</script>

<template>
  <BaseDialog :open="open" title="额度" size="lg" @update:open="(v) => !v && (account = null)">
    <template v-if="shown" #description>
      <span class="wrap-anywhere">{{ accountLabel(shown) }}</span>
      <template v-if="shown.quota_refreshed_at">
        ·
        <span :class="quotaStale(shown, quotaRefresh) && 'text-amber-600 dark:text-amber-400'" :title="fmtTime(shown.quota_refreshed_at)">
          更新于 {{ fmtAgo(shown.quota_refreshed_at) }}<template v-if="quotaStale(shown, quotaRefresh)">，可能已过期</template>
        </span>
      </template>
    </template>
    <div v-if="shown" class="space-y-5">
      <div class="space-y-2.5 rounded-lg border px-4 py-3 text-sm">
        <QuotaWindowList :account="shown" :low-quota="lowQuota" />
        <AccountQuotaForecast v-if="forecastable(shown.quota)" :account="shown" />
      </div>
      <AccountPaidCredits v-if="shown.credits" :account="shown" @changed="emit('changed')" />
      <AccountResetCredits v-if="shown.reset_credits != null" :account="shown" :auto-global="resetCreditAuto" @changed="emit('changed')" />
    </div>
    <template #footer>
      <Button variant="outline" class="sm:mr-auto" @click="emit('settings')">额度设置</Button>
      <Button variant="outline" @click="account = null">关闭</Button>
    </template>
  </BaseDialog>
</template>
