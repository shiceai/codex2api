<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ComboboxAnchor, ComboboxInput, ComboboxRoot } from 'reka-ui'
import { ComboboxGroup, ComboboxItem, ComboboxList } from '@/components/ui/combobox'
import { TagsInput, TagsInputInput, TagsInputItem, TagsInputItemDelete, TagsInputItemText } from '@/components/ui/tags-input'

// 带联想的标签输入框（shadcn TagsInput + Combobox 的组合做法）：Key 的允许模型、账号标签用。输入时从 suggestions 里联想，
// 回车或分隔符（delimiter，默认逗号和空白）把输入的内容直接加成标签；不分大小写去重。
// 列表会盖住下面的按钮（如保存）：没有可联想的项时不弹出，加完一个标签（回车、失焦、选联想项）就收起，再输入时才弹出，
// 这样输入后直接点保存能点到按钮。回车由 TagsInput 处理（输入框有内容时不会提交外层表单），不能在输入框上再拦回车，
// 否则 TagsInput 当作别人处理过、不加标签。
const model = defineModel<string[]>({ required: true })
const props = withDefaults(
  defineProps<{ suggestions: string[]; id?: string; placeholder?: string; delimiter?: RegExp; maxlength?: number }>(),
  { delimiter: () => /[,，\s]+/ },
)

const search = ref('')
const open = ref(false)
watch(search, (q) => q && (open.value = true))
const filtered = computed(() => {
  const q = search.value.trim().toLowerCase()
  const chosen = new Set(model.value.map((m) => m.toLowerCase()))
  return props.suggestions.filter((s) => !chosen.has(s.toLowerCase()) && (!q || s.toLowerCase().includes(q))).slice(0, 50)
})

function add(v: string) {
  if (!model.value.some((m) => m.toLowerCase() === v.toLowerCase())) model.value = [...model.value, v]
  search.value = ''
  open.value = false
}
// 手动输入的标签：去首尾空白，和已有的不分大小写重复时不加（TagsInput 只按原样去重）。
function onUpdate(list: unknown[]) {
  const out: string[] = []
  for (const raw of list) {
    const v = String(raw).trim()
    if (v && !out.some((m) => m.toLowerCase() === v.toLowerCase())) out.push(v)
  }
  model.value = out
  search.value = ''
  open.value = false
}
</script>

<template>
  <ComboboxRoot
    :open="open && filtered.length > 0"
    :ignore-filter="true"
    :reset-search-term-on-blur="false"
    class="w-full"
    @update:open="(v: boolean) => (open = v)"
  >
    <ComboboxAnchor as-child>
      <TagsInput :model-value="model" :delimiter="delimiter" add-on-paste add-on-blur class="w-full gap-1.5 px-2 py-1.5" @update:model-value="onUpdate">
        <TagsInputItem v-for="m in model" :key="m" :value="m">
          <TagsInputItemText class="text-xs" />
          <TagsInputItemDelete />
        </TagsInputItem>
        <ComboboxInput v-model="search" as-child>
          <TagsInputInput :id="id" :placeholder="model.length ? '' : placeholder" :max-length="maxlength" class="min-w-40" @focus="open = true" />
        </ComboboxInput>
      </TagsInput>
    </ComboboxAnchor>
    <ComboboxList align="start" class="w-(--reka-popper-anchor-width) p-1">
      <ComboboxGroup>
        <ComboboxItem v-for="s in filtered" :key="s" :value="s" class="text-xs" @select.prevent="add(s)">{{ s }}</ComboboxItem>
      </ComboboxGroup>
    </ComboboxList>
  </ComboboxRoot>
</template>
