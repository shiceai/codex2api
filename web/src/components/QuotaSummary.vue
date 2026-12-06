<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { fmtAgo, fmtTime } from '@/lib/utils'
import { fmtPercent, isLow, quotaStale, tightest } from '@/lib/quota'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import QuotaMeter from './QuotaMeter.vue'

// 账号的额度：最紧的额度窗口（剩余最少）的进度条和百分比，低于避让阈值时百分比标红。悬停看各窗口的剩余、适用的模型、
// 重置时间和查询时间；额度可能已过期（停用、太久没刷新）时淡显。还没查过额度、上游没给时显示"—"。
// row 为 true 时是手机卡片里的一行（进度条拉长）。
const props = defineProps<{ account: Account; lowQuota: number; quotaRefresh: number; row?: boolean }>()

const windows = computed(() => props.account.quota ?? [])
const tight = computed(() => tightest(windows.value))
const stale = computed(() => quotaStale(props.account, props.quotaRefresh))
</script>

<template>
  <span v-if="!tight" class="text-muted-foreground">—</span>
  <Tooltip v-else>
    <TooltipTrigger as-child>
      <span :class="['inline-flex cursor-default items-center gap-2', row ? 'w-full' : '', stale ? 'opacity-50' : '']">
        <QuotaMeter :value="tight.remaining" :class="row ? 'flex-1' : 'w-16'" />
        <span :class="['w-10 text-right text-xs tabular-nums', isLow(tight.remaining, lowQuota) ? 'text-destructive' : 'text-muted-foreground']">
          {{ fmtPercent(tight.remaining) }}
        </span>
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-80">
      <div class="space-y-0.5">
        <div v-for="w in windows" :key="w.name">
          {{ w.name }}：剩余 {{ fmtPercent(w.remaining) }}<template v-if="w.reset_at">，{{ fmtTime(w.reset_at) }} 重置</template>
          <div v-if="w.models?.length" class="opacity-80">适用 {{ w.models.join('、') }}</div>
        </div>
        <div class="opacity-70">查询于 {{ fmtAgo(account.quota_refreshed_at) }}<template v-if="stale">，可能已过期</template></div>
      </div>
    </TooltipContent>
  </Tooltip>
</template>
