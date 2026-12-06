<script setup lang="ts">
import { computed } from 'vue'
import { Plus } from '@lucide/vue'
import { ListboxItem } from 'reka-ui'
import { useCommand } from '@/components/ui/command'

// 选择器（Popover + Command）里的"新建「xxx」"一项：搜索框里输入的名称和已有的都不同（不分大小写）时出现，选中后
// 把名称交给使用方新建。要放在 Command 里面（读它的搜索词）、CommandGroup 外面。
// 不用 CommandItem：Command 在搜索词变化时按各项当时的文字过滤，这一项的文字跟着搜索词变，会被当成不匹配，
// 所在的组也会被藏起来。直接用 reka 的 ListboxItem（样式同 CommandItem），仍在同一个列表里，方向键、回车都能选。
const props = defineProps<{ existing: string[]; label: string }>()
const emit = defineEmits<{ create: [name: string] }>()
const { filterState } = useCommand()
// 列表里这一项的值，和真实选项（分组 ID、标签名）不会重复。
const createValue = '\u0000create'
const name = computed(() => filterState.search.trim())
const show = computed(() => !!name.value && !props.existing.some((e) => e.toLowerCase() === name.value.toLowerCase()))
function onSelect() {
  const v = name.value
  filterState.search = ''
  emit('create', v)
}
</script>

<template>
  <div v-if="show" class="px-1 pb-1">
    <ListboxItem
      :value="`\u0000create`"
      data-slot="command-item"
      class="relative flex cursor-default items-center gap-2 rounded-sm px-2 py-1.5 text-sm outline-hidden select-none data-highlighted:bg-muted data-highlighted:text-foreground [&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*=size-])]:size-4"
      @select="onSelect"
    >
      <Plus />
      <span class="min-w-0 truncate">{{ label }}「{{ name }}」</span>
    </ListboxItem>
  </div>
</template>
