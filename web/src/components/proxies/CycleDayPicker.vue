<script setup lang="ts">
import type { ComponentPublicInstance } from 'vue'
import { nextTick, ref, watch } from 'vue'
import { ChevronDownIcon } from '@lucide/vue'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'

// 每月几号（1～31）：触发按钮的样子同下拉框，点开是 7 列的日期格子（像日历的一个月，不带星期），点一下就选中并收起。
// 方向键在格子间移动（左右一天、上下一周，Home、End 到首尾），回车或空格选中。代理流量的重置日用。
// 31 项的下拉会撑满整个窗口，所以不用 Select。
const props = defineProps<{ modelValue?: number; id?: string; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [day: number] }>()

const days = Array.from({ length: 31 }, (_, i) => i + 1)
const open = ref(false)
// 能 Tab 到的格子（同一时间只有一个），打开时是选中的那天。
const active = ref(1)
const cells: (HTMLButtonElement | null)[] = []

watch(open, (o) => {
  if (o) active.value = props.modelValue ?? 1
})

function setCell(d: number, el: Element | ComponentPublicInstance | null) {
  cells[d - 1] = el as HTMLButtonElement | null
}
function focusCell(d: number) {
  active.value = d
  cells[d - 1]?.focus()
}
// 打开时焦点落在选中的那天，不落在浮层本身。
function onOpenFocus(e: Event) {
  e.preventDefault()
  void nextTick(() => focusCell(active.value))
}
const steps: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -7, ArrowDown: 7 }
function onKey(e: KeyboardEvent) {
  let d: number
  if (e.key in steps) d = active.value + steps[e.key]!
  else if (e.key === 'Home') d = 1
  else if (e.key === 'End') d = days.length
  else return
  e.preventDefault()
  if (d >= 1 && d <= days.length) focusCell(d)
}
function pick(d: number) {
  open.value = false
  if (d !== props.modelValue) emit('update:modelValue', d)
}
</script>

<template>
  <Popover v-model:open="open">
    <PopoverTrigger as-child>
      <button
        :id="id"
        type="button"
        :disabled="disabled"
        class="flex h-9 w-32 items-center justify-between gap-1.5 rounded-md border border-input bg-transparent py-2 pr-2 pl-2.5 text-sm whitespace-nowrap shadow-xs transition-[color,box-shadow] outline-none focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:opacity-50 dark:bg-input/30 dark:hover:bg-input/50"
      >
        <span :class="modelValue ? undefined : 'text-muted-foreground'">每月 {{ modelValue ?? 1 }} 日</span>
        <ChevronDownIcon class="pointer-events-none size-4 shrink-0 text-muted-foreground" />
      </button>
    </PopoverTrigger>
    <PopoverContent align="end" :collision-padding="8" class="w-auto gap-2 p-3" @open-auto-focus="onOpenFocus">
      <div role="group" aria-label="每月几号开始新的一期" class="grid grid-cols-7 gap-1" @keydown="onKey">
        <button
          v-for="d in days"
          :key="d"
          :ref="(el) => setCell(d, el)"
          type="button"
          :tabindex="d === active ? 0 : -1"
          :aria-pressed="d === modelValue"
          :aria-label="`每月 ${d} 日`"
          :class="[
            'flex size-8 items-center justify-center rounded-md text-sm tabular-nums outline-none focus-visible:ring-3 focus-visible:ring-ring/50',
            d === modelValue ? 'bg-primary text-primary-foreground hover:bg-primary/90' : 'hover:bg-muted',
          ]"
          @click="pick(d)"
          @focus="active = d"
        >
          {{ d }}
        </button>
      </div>
      <p class="text-xs text-muted-foreground">没有这天的月份按月底</p>
    </PopoverContent>
  </Popover>
</template>
