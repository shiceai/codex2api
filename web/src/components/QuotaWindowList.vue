<script setup lang="ts">
import type { Account } from '@/api/client'
import { fmtTime } from '@/lib/utils'
import { fmtPercent, isLow } from '@/lib/quota'
import QuotaMeter from './QuotaMeter.vue'

// 额度窗口列表：每个窗口一行，名称、剩余比例的进度条和百分比（低于避让阈值 lowQuota 标红），下面是适用的模型、
// 重置时间和额度设置（调度上限、重置后开窗）；还没查到、上游没给时写一行说明。额度弹窗和账号详情共用，外框由使用方给。
const props = defineProps<{ account: Account; lowQuota: number }>()

// capOf 是窗口的调度上限（百分比），没设时为 0；openOf 是窗口重置后开窗用的模型，没设时为空。
const capOf = (name: string) => props.account.quota_settings?.[name]?.limit ?? 0
const openOf = (name: string) => props.account.quota_settings?.[name]?.open_model ?? ''
</script>

<template>
  <div v-for="w in account.quota" :key="w.name" class="space-y-1">
    <div class="flex items-center gap-3">
      <span class="w-16 shrink-0 truncate" :title="w.name">{{ w.name }}</span>
      <QuotaMeter :value="w.remaining" class="h-1.5 flex-1" />
      <span :class="['w-18 shrink-0 text-right whitespace-nowrap tabular-nums', isLow(w.remaining, lowQuota) && 'text-destructive']">剩余 {{ fmtPercent(w.remaining) }}</span>
    </div>
    <div v-if="w.models?.length || w.reset_at || capOf(w.name) || openOf(w.name)" class="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground tabular-nums">
      <span v-if="w.models?.length">适用 {{ w.models.join('、') }}</span>
      <span v-if="w.reset_at">{{ fmtTime(w.reset_at) }} 重置</span>
      <span v-if="account.quota_capped?.includes(w.name)" class="text-amber-600 dark:text-amber-400">到了调度上限 {{ capOf(w.name) }}%，暂停派发</span>
      <span v-else-if="capOf(w.name)">调度上限 {{ capOf(w.name) }}%</span>
      <span v-if="openOf(w.name) && !w.models?.length">重置后用 {{ openOf(w.name) }} 开窗</span>
    </div>
  </div>
  <p v-if="!account.quota" class="text-muted-foreground">还没查到额度，同步后显示</p>
  <p v-else-if="!account.quota.length" class="text-muted-foreground">上游没有给出额度</p>
</template>
