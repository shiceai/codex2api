<script setup lang="ts">
import { Info } from '@lucide/vue'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'

// 标题旁的 ⓘ：点开看背景和原理（Popover，手机上也能点）。label 是它说明的对象，用作读屏名称。
// 设置页卡片（SettingCard）和概览的卡片标题都用它。
defineProps<{ label: string }>()
</script>

<template>
  <Popover>
    <PopoverTrigger as-child>
      <button
        type="button"
        :aria-label="`${label}：说明`"
        class="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        <Info class="size-3.5" />
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-80 space-y-2 text-sm leading-relaxed font-normal">
      <slot />
    </PopoverContent>
  </Popover>
</template>
