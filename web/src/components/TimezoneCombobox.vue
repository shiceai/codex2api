<script setup lang="ts">
import { computed, ref } from 'vue'
import { CheckIcon, ChevronDownIcon } from '@lucide/vue'
import {
  Combobox,
  ComboboxAnchor,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxItemIndicator,
  ComboboxList,
  ComboboxTrigger,
  ComboboxViewport,
  ComboboxVirtualizer,
} from '@/components/ui/combobox'
import { cn } from '@/lib/utils'

// 时区下拉框（shadcn Combobox）：浏览器自带的 IANA 时区列表，可搜索，每项带现在的 UTC 偏移。第一项表示不指定
// （值为空串），文字由 emptyLabel 给，如"不设置""跟随出口（Asia/Tokyo）"。代理的时区、默认时区用。
// 四百多项一次画出来要近一秒，所以用虚拟滚动只画看得见的几行；虚拟滚动时组件不自己筛选，按搜索词在这里筛。
const props = defineProps<{ emptyLabel: string; disabled?: boolean; id?: string; ariaLabel?: string; class?: string }>()
const model = defineModel<string>({ required: true })

// 空串当不了选项的值，用 NONE 代替。
const NONE = '-'
const choice = computed({
  get: () => model.value || NONE,
  set: (v: string) => (model.value = v === NONE ? '' : v),
})

// Chromium 的列表沿用 CLDR 的旧名（如 Asia/Calcutta），换成现在的 IANA 名，和出口测出的、系统里的名字一致，
// 搜新名字也搜得到。CLDR 不改已有的名字，这张表不会变长。
const renamed: Record<string, string> = {
  'Africa/Asmera': 'Africa/Asmara',
  'America/Buenos_Aires': 'America/Argentina/Buenos_Aires',
  'America/Catamarca': 'America/Argentina/Catamarca',
  'America/Coral_Harbour': 'America/Atikokan',
  'America/Cordoba': 'America/Argentina/Cordoba',
  'America/Godthab': 'America/Nuuk',
  'America/Indianapolis': 'America/Indiana/Indianapolis',
  'America/Jujuy': 'America/Argentina/Jujuy',
  'America/Louisville': 'America/Kentucky/Louisville',
  'America/Mendoza': 'America/Argentina/Mendoza',
  'Asia/Calcutta': 'Asia/Kolkata',
  'Asia/Katmandu': 'Asia/Kathmandu',
  'Asia/Rangoon': 'Asia/Yangon',
  'Asia/Saigon': 'Asia/Ho_Chi_Minh',
  'Atlantic/Faeroe': 'Atlantic/Faroe',
  'Europe/Kiev': 'Europe/Kyiv',
  'Pacific/Enderbury': 'Pacific/Kanton',
  'Pacific/Ponape': 'Pacific/Pohnpei',
  'Pacific/Truk': 'Pacific/Chuuk',
}

let nameCache: string[] | null = null
function zoneNames(): string[] {
  if (nameCache) return nameCache
  const intl = Intl as unknown as { supportedValuesOf?: (key: string) => string[] }
  const names = new Set((intl.supportedValuesOf?.('timeZone') ?? []).map((n) => renamed[n] ?? n))
  names.add('UTC')
  return (nameCache = [...names].sort())
}

// 偏移只给画出来的行算（每个时区要建一个格式化器），算过的记住；浏览器不认识的不显示偏移。
const offsetCache = new Map<string, string>()
function offsetOf(name: string): string {
  let offset = offsetCache.get(name)
  if (offset !== undefined) return offset
  try {
    const part = new Intl.DateTimeFormat('en-US', { timeZone: name, timeZoneName: 'shortOffset' })
      .formatToParts(new Date())
      .find((p) => p.type === 'timeZoneName')
    offset = (part?.value ?? '').replace('GMT', 'UTC')
    if (offset === 'UTC') offset = 'UTC+0'
  } catch {
    offset = ''
  }
  offsetCache.set(name, offset)
  return offset
}

const search = ref('')
// 下拉框打开时才用到。当前值不在浏览器的列表里时（如服务器认、浏览器不认的旧名字）也要能显示和保留。
// 搜索不分大小写，空格当下划线（New York 能搜到 America/New_York）。
const options = computed(() => {
  const names = zoneNames()
  const all = model.value && !names.includes(model.value) ? [model.value, ...names] : names
  const term = search.value.trim().toLowerCase()
  if (!term) return [NONE, ...all]
  const key = term.replace(/\s+/g, '_')
  const hits = all.filter((n) => n.toLowerCase().includes(key))
  return props.emptyLabel.toLowerCase().includes(term) ? [NONE, ...hits] : hits
})
const label = (v: string) => (v === NONE ? props.emptyLabel : v)
</script>

<template>
  <Combobox v-model="choice" :disabled="disabled">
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
      <ComboboxInput v-model="search" :display-value="() => ''" placeholder="搜索时区，如 New_York" />
      <ComboboxEmpty>没有这个时区</ComboboxEmpty>
      <ComboboxViewport>
        <ComboboxVirtualizer v-slot="{ option }" :options="options" :estimate-size="32" :text-content="label">
          <ComboboxItem :value="option" :text-value="label(option)">
            <span v-if="option === NONE" class="truncate text-muted-foreground">{{ emptyLabel }}</span>
            <template v-else>
              <span class="min-w-0 flex-1 truncate">{{ option }}</span>
              <span class="shrink-0 text-xs text-muted-foreground tabular-nums">{{ offsetOf(option) }}</span>
            </template>
            <ComboboxItemIndicator><CheckIcon /></ComboboxItemIndicator>
          </ComboboxItem>
        </ComboboxVirtualizer>
      </ComboboxViewport>
    </ComboboxList>
  </Combobox>
</template>
