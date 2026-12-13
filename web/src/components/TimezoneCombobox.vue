<script setup lang="ts">
import { computed, ref } from 'vue'
import { CheckIcon, ChevronDownIcon } from '@lucide/vue'
import {
  Combobox,
  ComboboxAnchor,
  ComboboxEmpty,
  ComboboxGroup,
  ComboboxInput,
  ComboboxItem,
  ComboboxItemIndicator,
  ComboboxList,
  ComboboxTrigger,
  ComboboxViewport,
} from '@/components/ui/combobox'
import { cn } from '@/lib/utils'

// 时区下拉框（shadcn Combobox）：浏览器自带的 IANA 时区列表，可搜索，每项带现在的 UTC 偏移。第一项表示不指定
// （值为空串），文字由 emptyLabel 给，如"不设置""跟随出口（Asia/Tokyo）"。代理的时区、默认时区用。
const props = defineProps<{ emptyLabel: string; disabled?: boolean; id?: string; ariaLabel?: string; class?: string }>()
const model = defineModel<string>({ required: true })

// 空串当不了选项的值，用 NONE 代替。
const NONE = '-'
const choice = computed({
  get: () => model.value || NONE,
  set: (v: string) => (model.value = v === NONE ? '' : v),
})

interface Zone {
  name: string
  offset: string
}
// zoneList 第一次打开时算一次（四百多个时区，各算一次偏移），之后复用。
let zoneCache: Zone[] | null = null
function zoneList(): Zone[] {
  if (zoneCache) return zoneCache
  const intl = Intl as unknown as { supportedValuesOf?: (key: string) => string[] }
  const names = intl.supportedValuesOf?.('timeZone') ?? []
  if (!names.includes('UTC')) names.push('UTC')
  const now = new Date()
  zoneCache = names.map((name) => {
    let offset = ''
    try {
      const part = new Intl.DateTimeFormat('en-US', { timeZone: name, timeZoneName: 'shortOffset' })
        .formatToParts(now)
        .find((p) => p.type === 'timeZoneName')
      offset = (part?.value ?? '').replace('GMT', 'UTC')
    } catch {
      // 浏览器不认识的就不显示偏移
    }
    return { name, offset: offset === 'UTC' ? 'UTC+0' : offset }
  })
  return zoneCache
}

const zones = ref<Zone[]>([])
function onOpen(open: boolean) {
  if (open && !zones.value.length) zones.value = zoneList()
}
// 当前值不在浏览器的列表里时（如服务器认、浏览器不认的旧名字）也要能显示和保留。
const shown = computed(() => {
  const list = zones.value
  if (model.value && list.length && !list.some((z) => z.name === model.value)) return [{ name: model.value, offset: '' }, ...list]
  return list
})
</script>

<template>
  <Combobox v-model="choice" :disabled="disabled" @update:open="onOpen">
    <ComboboxAnchor as-child>
      <ComboboxTrigger as-child>
        <button
          :id="id"
          type="button"
          :aria-label="ariaLabel"
          :class="
            cn(
              'flex h-9 w-60 max-w-full items-center justify-between gap-1.5 rounded-md border border-input bg-transparent py-2 pr-2 pl-2.5 text-sm whitespace-nowrap shadow-xs transition-[color,box-shadow] outline-none focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:opacity-50 dark:bg-input/30 dark:hover:bg-input/50',
              props.class,
            )
          "
        >
          <span class="truncate" :class="!model && 'text-muted-foreground'">{{ model || emptyLabel }}</span>
          <ChevronDownIcon class="pointer-events-none size-4 shrink-0 text-muted-foreground" />
        </button>
      </ComboboxTrigger>
    </ComboboxAnchor>
    <ComboboxList align="start" class="w-(--reka-combobox-trigger-width) min-w-64">
      <ComboboxInput :display-value="() => ''" placeholder="搜索时区，如 New_York" />
      <ComboboxEmpty>没有这个时区</ComboboxEmpty>
      <ComboboxViewport>
        <ComboboxGroup>
          <ComboboxItem :value="NONE" :text-value="emptyLabel">
            <span class="truncate text-muted-foreground">{{ emptyLabel }}</span>
            <ComboboxItemIndicator><CheckIcon /></ComboboxItemIndicator>
          </ComboboxItem>
          <ComboboxItem v-for="z in shown" :key="z.name" :value="z.name" :text-value="z.name">
            <span class="min-w-0 flex-1 truncate">{{ z.name }}</span>
            <span class="shrink-0 text-xs text-muted-foreground tabular-nums">{{ z.offset }}</span>
            <ComboboxItemIndicator><CheckIcon /></ComboboxItemIndicator>
          </ComboboxItem>
        </ComboboxGroup>
      </ComboboxViewport>
    </ComboboxList>
  </Combobox>
</template>
