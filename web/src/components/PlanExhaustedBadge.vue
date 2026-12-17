<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { fmtTime } from '@/lib/utils'
import { creditsBadge, planExhausted } from '@/lib/quota'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import DotBadge from './DotBadge.vue'

// 套餐额度用完：账号级的额度窗口用完了、还没到重置时显示橙点标签，在扣点数接着用时是"扣点数"，否则是"额度用完"
// （号池到重置为止不派新请求）；点开看是哪个窗口、什么时候重置、点数余额（点击而不是悬停，手机上也能看）。
const props = defineProps<{ account: Pick<Account, 'quota' | 'credits' | 'use_credits' | 'on_credits'> }>()

const exhausted = computed(() => planExhausted(props.account.quota))
const credits = computed(() => (props.account.credits ? creditsBadge(props.account.credits).text : ''))
</script>

<template>
  <Popover v-if="account.on_credits || exhausted">
    <PopoverTrigger as-child>
      <button type="button" class="rounded-4xl outline-none focus-visible:ring-2 focus-visible:ring-ring/50" aria-label="套餐额度用完了，点开查看">
        <DotBadge tone="warning" class="cursor-pointer hover:bg-muted">{{ account.on_credits ? '扣点数' : '额度用完' }}</DotBadge>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" :collision-padding="8" class="w-auto max-w-[min(22rem,calc(100vw-2rem))] min-w-56 gap-2 p-3 text-sm">
      <p class="font-semibold">{{ account.on_credits ? '套餐额度用完，正在扣点数' : '套餐额度用完，暂停派发' }}</p>
      <div v-if="exhausted" class="space-y-0.5">
        <div class="flex justify-between gap-4">
          <span>{{ exhausted.name }}</span>
          <span class="tabular-nums">剩余 0%</span>
        </div>
        <div class="text-xs text-muted-foreground tabular-nums">
          <template v-if="exhausted.reset_at">{{ fmtTime(exhausted.reset_at) }} 重置后恢复</template>
          <template v-else>重置时间未知，刷新出新额度后恢复</template>
        </div>
      </div>
      <div v-if="credits" class="flex justify-between gap-4">
        <span>点数</span>
        <span class="tabular-nums">{{ credits }}</span>
      </div>
      <p v-if="!account.on_credits && account.credits?.usable && !account.use_credits" class="text-xs text-muted-foreground">在额度里打开点数续用可接着用</p>
    </PopoverContent>
  </Popover>
</template>
