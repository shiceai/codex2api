<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { fmtAgo, fmtTime } from '@/lib/utils'
import { creditsLeft, fmtCredits, fmtPercent, quotaStale } from '@/lib/quota'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import QuotaMeter from './QuotaMeter.vue'

// 账号的 credit 额度：剩余比例的进度条和百分比，低于避让阈值时百分比标红。悬停看已用 / 总量、订阅、试用、奖励各部分、
// 重置时间和查询时间；额度可能已过期（停用、太久没刷新）时淡显。还没查过额度时显示"—"。
// row 为 true 时是手机卡片里的一行（进度条拉长）。
const props = defineProps<{ account: Account; lowQuota: number; quotaRefresh: number; row?: boolean }>()

const credits = computed(() => props.account.subscription?.credits ?? null)
const left = computed(() => creditsLeft(credits.value))
const stale = computed(() => quotaStale(props.account, props.quotaRefresh))
const low = computed(() => left.value != null && props.lowQuota > 0 && left.value * 100 < props.lowQuota)
const parts = computed(() => {
  const c = credits.value
  if (!c) return []
  const out = [{ label: '订阅', ...c.plan }]
  if (c.trial) out.push({ label: '试用', ...c.trial })
  if (c.bonus) out.push({ label: '奖励', ...c.bonus })
  return out
})
</script>

<template>
  <span v-if="left == null" class="text-muted-foreground">—</span>
  <Tooltip v-else>
    <TooltipTrigger as-child>
      <span :class="['inline-flex cursor-default items-center gap-2', row ? 'w-full' : '', stale ? 'opacity-50' : '']">
        <QuotaMeter :value="left" :class="row ? 'flex-1' : 'w-16'" />
        <span :class="['w-10 text-right text-xs tabular-nums', low ? 'text-destructive' : 'text-muted-foreground']">{{ fmtPercent(left) }}</span>
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <div>已用 {{ fmtCredits(credits!.used) }} / {{ fmtCredits(credits!.limit) }} credit</div>
        <div v-for="p in parts" :key="p.label" class="opacity-80">{{ p.label }}：{{ fmtCredits(p.used) }} / {{ fmtCredits(p.limit) }}</div>
        <div v-if="credits!.reset_at">{{ fmtTime(credits!.reset_at) }} 重置</div>
        <div class="opacity-70">查询于 {{ fmtAgo(account.subscription!.checked_at) }}<template v-if="stale">，可能已过期</template></div>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
