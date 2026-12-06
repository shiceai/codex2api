<script setup lang="ts">
import { ref } from 'vue'
import { Plus } from '@lucide/vue'
import { api, type Account, type AccountGroup } from '@/api/client'
import { toastError } from '@/lib/toast'
import { Command, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import CommandCreateItem from '@/components/CommandCreateItem.vue'

// 账号的分组：显示分组名称（悬停出浅灰底，没分组时是虚线框"+ 分组"），点击弹出可搜索的分组列表（shadcn Popover + Command），
// 选一个就立即保存；输入不存在的名称可以新建并分进去。账号列表的分组列、手机卡片、账号详情共用。
const props = defineProps<{ account: Account; groups: AccountGroup[] }>()
// class 等属性落到触发按钮上（Popover 根不渲染元素）。
defineOptions({ inheritAttrs: false })
const emit = defineEmits<{ changed: [] }>()
const open = ref(false)

const name = () => props.groups.find((g) => g.id === props.account.group_id)?.name ?? ''
const settingsPath = () => `/api/admin/accounts/${props.account.id}/settings`

async function choose(id: number) {
  open.value = false
  if (id === props.account.group_id) return
  try {
    await api.put(settingsPath(), { group_id: id })
  } catch (e) {
    toastError(`设置分组失败：${props.account.email}`, e)
  }
  emit('changed')
}
async function create(groupName: string) {
  open.value = false
  try {
    const res = await api.post<{ group: AccountGroup }>('/api/admin/account-groups', { name: groupName })
    await api.put(settingsPath(), { group_id: res.group.id })
  } catch (e) {
    toastError(`新建分组失败：${groupName}`, e)
  }
  emit('changed')
}
</script>

<template>
  <Popover v-model:open="open">
    <PopoverTrigger as-child>
      <button
        v-if="name()"
        v-bind="$attrs"
        type="button"
        class="inline-flex max-w-full cursor-pointer items-center rounded-md px-1.5 py-0.5 text-left outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50"
        :aria-label="`修改分组：${name()}`"
      >
        <span class="min-w-0 truncate">{{ name() }}</span>
      </button>
      <button
        v-else
        v-bind="$attrs"
        type="button"
        class="inline-flex cursor-pointer items-center gap-0.5 rounded-md border border-dashed px-1.5 py-0.5 text-xs whitespace-nowrap text-muted-foreground outline-none hover:border-foreground/30 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50"
      >
        <Plus class="size-3" />分组
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-56 p-0">
      <Command>
        <CommandInput placeholder="搜索或新建分组" maxlength="32" />
        <CommandList>
          <CommandGroup>
            <CommandItem v-for="g in groups" :key="g.id" :value="`group:${g.id}`" :data-checked="g.id === account.group_id" @select="choose(g.id)">
              <span class="min-w-0 truncate">{{ g.name }}</span>
            </CommandItem>
            <CommandItem value="group:0" :data-checked="!account.group_id" class="text-muted-foreground" @select="choose(0)">未分组</CommandItem>
          </CommandGroup>
          <CommandCreateItem :existing="groups.map((g) => g.name)" label="新建分组" @create="create" />
        </CommandList>
      </Command>
    </PopoverContent>
  </Popover>
</template>
