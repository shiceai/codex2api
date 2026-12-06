<script setup lang="ts">
import { computed } from 'vue'
import { Search } from '@lucide/vue'
import { ListboxItem } from 'reka-ui'
import { useCommand } from '@/components/ui/command'

// 用量搜索列表最后的"按请求 ID 查找「xxx」"：搜索框里有内容时出现，选中后把内容当请求 ID 查。要放在 Command 里面
// （读它的搜索词）、CommandGroup 外面；不用 CommandItem 的原因同 CommandCreateItem（文字跟着搜索词变，会被过滤掉）。
const emit = defineEmits<{ select: [id: string] }>()
const { filterState } = useCommand()
const text = computed(() => filterState.search.trim())
function onSelect() {
  const v = text.value
  filterState.search = ''
  emit('select', v)
}
</script>

<template>
  <div v-if="text" class="px-1 pb-1">
    <ListboxItem
      :value="`\u0000request-id`"
      data-slot="command-item"
      class="relative flex cursor-default items-center gap-2 rounded-sm px-2 py-1.5 text-sm outline-hidden select-none data-highlighted:bg-muted data-highlighted:text-foreground [&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*=size-])]:size-4"
      @select="onSelect"
    >
      <Search />
      <span class="min-w-0 truncate">按请求 ID 查找「<span class="font-mono">{{ text }}</span>」</span>
    </ListboxItem>
  </div>
</template>
