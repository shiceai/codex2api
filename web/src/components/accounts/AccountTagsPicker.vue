<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Pencil, Plus } from '@lucide/vue'
import { toast } from 'vue-sonner'
import { api, type Account } from '@/api/client'
import { tagMaxLength } from '@/lib/groups'
import { toastError } from '@/lib/toast'
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import CommandCreateItem from '@/components/CommandCreateItem.vue'

// 账号的标签：显示标签（没有时是虚线框"+ 标签"），点击弹出可搜索的标签列表（shadcn Popover + Command，写法同 GitHub
// 的 labels）：账号有的打勾，点一下加上或去掉，立即保存；输入新的名称可以新建。列表里是所有账号用过的标签，账号自己的排前面。
// 账号列表的邮箱下面、手机卡片、账号详情共用。
const props = defineProps<{ account: Account; suggestions: string[] }>()
// class 等属性落到触发按钮上（Popover 根不渲染元素）。
defineOptions({ inheritAttrs: false })
const emit = defineEmits<{ changed: [] }>()
const open = ref(false)
const maxTags = 10

// 浮层里的勾选状态：点了先改这里（立即看到），保存按顺序排队，失败时提示并按服务端重新加载。
const local = ref<string[]>([])
watch(
  () => props.account.tags,
  (t) => (local.value = [...(t ?? [])]),
  { immediate: true },
)
const has = (t: string) => local.value.some((x) => x.toLowerCase() === t.toLowerCase())
// 列表顺序在打开时定下（账号自己的在前），打开期间勾选、去掉不重排，新建的接在后面。
const order = ref<string[]>([])
watch(open, (o) => o && (order.value = [...local.value, ...props.suggestions.filter((t) => !has(t))]))
const options = computed(() => [...order.value, ...local.value.filter((t) => !order.value.some((x) => x.toLowerCase() === t.toLowerCase()))])

let queue: Promise<unknown> = Promise.resolve()
function save(next: string[]) {
  local.value = next
  queue = queue.then(async () => {
    try {
      await api.put(`/api/admin/accounts/${props.account.id}/settings`, { tags: next })
    } catch (e) {
      toastError(`修改标签失败：${props.account.email}`, e)
    }
    emit('changed')
  })
}
function toggle(t: string) {
  if (has(t)) {
    save(local.value.filter((x) => x.toLowerCase() !== t.toLowerCase()))
    return
  }
  add(t)
}
function add(t: string) {
  if (has(t)) return
  if (local.value.length >= maxTags) {
    toast.error(`一个账号最多 ${maxTags} 个标签`)
    return
  }
  save([...local.value, t])
}
</script>

<template>
  <Popover v-model:open="open">
    <!-- 有没有标签都是同一个按钮：浮层开着时加上第一个、去掉最后一个标签，按钮不换元素，浮层不丢锚点 -->
    <PopoverTrigger as-child>
      <button
        v-bind="$attrs"
        type="button"
        :class="[
          'group/picker inline-flex max-w-full cursor-pointer items-center text-left text-xs outline-none focus-visible:ring-2 focus-visible:ring-ring/50',
          account.tags?.length
            ? 'flex-wrap gap-1 rounded-sm'
            : 'gap-0.5 rounded-md border border-dashed px-1.5 py-0.5 whitespace-nowrap text-muted-foreground hover:border-foreground/30 hover:text-foreground',
        ]"
        :aria-label="account.tags?.length ? `修改标签：${account.tags.join('、')}` : undefined"
      >
        <template v-if="account.tags?.length">
          <span v-for="t in account.tags" :key="t" class="max-w-40 truncate rounded-md bg-secondary px-1.5 py-0.5">{{ t }}</span>
          <Pencil class="size-3 shrink-0 text-muted-foreground opacity-0 transition-opacity group-hover/picker:opacity-100 group-focus-visible/picker:opacity-100" />
        </template>
        <template v-else><Plus class="size-3" />标签</template>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-56 p-0">
      <Command>
        <CommandInput placeholder="搜索或新建标签" :maxlength="tagMaxLength" />
        <CommandList>
          <CommandEmpty class="py-4 text-xs text-muted-foreground">输入名称新建标签</CommandEmpty>
          <CommandGroup>
            <CommandItem v-for="t in options" :key="t" :value="t" :data-checked="has(t)" @select="toggle(t)">
              <span class="min-w-0 truncate">{{ t }}</span>
            </CommandItem>
          </CommandGroup>
          <CommandCreateItem :existing="options" label="新建标签" @create="add" />
        </CommandList>
      </Command>
    </PopoverContent>
  </Popover>
</template>
