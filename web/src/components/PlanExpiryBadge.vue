<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { planExpiry } from '@/lib/plan'
import { fmtTime } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import DotBadge from './DotBadge.vue'

// 订阅到期：7 天内到期是橙点"订阅 N 天后到期"，到期 7 天内、套餐已降成 Free 是红点"订阅已过期"，其余不显示（见 planExpiry）。
// 点开看到期时间（点击而不是悬停，手机上也能看）。
const props = defineProps<{ account: Pick<Account, 'plan_expires_at' | 'tier'> }>()

const state = computed(() => planExpiry(props.account))
</script>

<template>
  <Popover v-if="state">
    <PopoverTrigger as-child>
      <button type="button" class="rounded-4xl outline-none focus-visible:ring-2 focus-visible:ring-ring/50" :aria-label="`${state.label}，点开查看`">
        <DotBadge :tone="state.tone" class="cursor-pointer hover:bg-muted">{{ state.label }}</DotBadge>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" :collision-padding="8" class="w-auto max-w-[min(20rem,calc(100vw-2rem))] min-w-48 gap-1 p-3 text-sm">
      <p class="font-semibold">{{ state.tone === 'danger' ? '订阅已过期' : '订阅快到期' }}</p>
      <p class="tabular-nums">{{ fmtTime(account.plan_expires_at) }} 到期</p>
      <p class="text-xs text-muted-foreground">{{ state.tone === 'danger' ? '套餐已降成 Free' : '到期没续费的话降成 Free' }}</p>
    </PopoverContent>
  </Popover>
</template>
