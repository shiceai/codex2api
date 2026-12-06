<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { cooldownGroups } from '@/lib/models'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import CooldownList from './CooldownList.vue'
import DotBadge from './DotBadge.vue'

// 账号的冷却：橙点标签"冷却 N"，N 按对外模型数（档位合成一个、不含内部模型，只有内部模型在冷却时按它们的条数），
// 没有生效中的冷却时不显示。点开是冷却列表（点击而不是悬停，手机上也能看），高度不超过屏幕可用空间，超出时列表内滚动。
const props = defineProps<{ account: Pick<Account, 'models' | 'cooldowns'> }>()

const count = computed(() => {
  const g = cooldownGroups(props.account)
  return g.listed.length || g.internal.length
})
</script>

<template>
  <Popover v-if="count">
    <PopoverTrigger as-child>
      <button
        type="button"
        class="rounded-4xl outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
        :aria-label="`${count} 个模型在冷却，点开查看`"
      >
        <DotBadge tone="warning" class="cursor-pointer hover:bg-muted">冷却 {{ count }}</DotBadge>
      </button>
    </PopoverTrigger>
    <PopoverContent
      align="start"
      :collision-padding="8"
      class="max-h-(--reka-popover-content-available-height) w-auto max-w-[min(24rem,calc(100vw-2rem))] min-w-64 gap-0 p-0"
    >
      <div class="shrink-0 border-b px-3 py-2 text-sm font-semibold">冷却中的模型</div>
      <div class="min-h-0 overflow-y-auto">
        <CooldownList :account="account" />
      </div>
    </PopoverContent>
  </Popover>
</template>
