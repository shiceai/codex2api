<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { fmtTime } from '@/lib/utils'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import DotBadge from './DotBadge.vue'

// 额度暂停：账号有额度窗口用到了调度上限时显示橙点标签"额度暂停"，点开列出是哪些窗口、用了多少、什么时候重置
// （点击而不是悬停，手机上也能看）。这些窗口管的模型到重置为止不派新请求。
const props = defineProps<{ account: Pick<Account, 'quota' | 'quota_settings' | 'quota_capped'> }>()

const rows = computed(() =>
  (props.account.quota_capped ?? []).map((name) => {
    const w = props.account.quota?.find((x) => x.name === name)
    return {
      name,
      used: w ? Math.min(100, Math.ceil((1 - w.remaining) * 100)) : null,
      limit: props.account.quota_settings?.[name]?.limit ?? 0,
      reset: w?.reset_at,
    }
  }),
)
</script>

<template>
  <Popover v-if="rows.length">
    <PopoverTrigger as-child>
      <button type="button" class="rounded-4xl outline-none focus-visible:ring-2 focus-visible:ring-ring/50" aria-label="额度用到了调度上限，点开查看">
        <DotBadge tone="warning" class="cursor-pointer hover:bg-muted">额度暂停</DotBadge>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" :collision-padding="8" class="w-auto max-w-[min(22rem,calc(100vw-2rem))] min-w-56 gap-2 p-3 text-sm">
      <p class="font-semibold">额度用到了调度上限</p>
      <div v-for="r in rows" :key="r.name" class="space-y-0.5">
        <div class="flex justify-between gap-4">
          <span>{{ r.name }}</span>
          <span class="tabular-nums">已用 {{ r.used ?? '?' }}% / 上限 {{ r.limit }}%</span>
        </div>
        <div v-if="r.reset" class="text-xs text-muted-foreground tabular-nums">{{ fmtTime(r.reset) }} 重置后恢复</div>
      </div>
    </PopoverContent>
  </Popover>
</template>
