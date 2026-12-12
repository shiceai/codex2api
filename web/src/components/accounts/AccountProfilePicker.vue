<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type Account, type ClientProfile } from '@/api/client'
import { toastError } from '@/lib/toast'
import { Command, CommandGroup, CommandItem, CommandList } from '@/components/ui/command'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'

// 账号的客户端画像：显示单独覆盖的画像名，没覆盖时灰字写"跟随默认（默认画像名）"（悬停出浅灰底），点击弹出画像列表
// （shadcn Popover + Command），选一个就立即保存，选"跟随默认"清除覆盖。全局默认在 设置 → 账号调度 改。账号详情用。
const props = defineProps<{ account: Account; profiles: ClientProfile[]; defaultProfile: string }>()
// class 等属性落到触发按钮上（Popover 根不渲染元素）。
defineOptions({ inheritAttrs: false })
const emit = defineEmits<{ changed: [] }>()
const open = ref(false)

const labelOf = (id: string) => props.profiles.find((p) => p.id === id)?.label ?? id
const overridden = computed(() => !!props.account.profile)

async function choose(id: string) {
  open.value = false
  if (id === props.account.profile) return
  try {
    await api.put(`/api/admin/accounts/${props.account.id}/settings`, { profile: id })
  } catch (e) {
    toastError(`设置客户端画像失败：${props.account.email}`, e)
  }
  emit('changed')
}
</script>

<template>
  <Popover v-model:open="open">
    <PopoverTrigger as-child>
      <button
        v-bind="$attrs"
        type="button"
        class="inline-flex max-w-full cursor-pointer items-center rounded-md px-1.5 py-0.5 text-left outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50"
        :aria-label="`修改客户端画像：${overridden ? labelOf(account.profile) : '跟随默认'}`"
      >
        <span v-if="overridden" class="min-w-0 truncate">{{ labelOf(account.profile) }}</span>
        <span v-else class="min-w-0 truncate text-muted-foreground">跟随默认（{{ labelOf(defaultProfile) }}）</span>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-60 p-0">
      <Command>
        <CommandList>
          <CommandGroup>
            <CommandItem value="profile:" :data-checked="!overridden" @select="choose('')">
              <span class="min-w-0 truncate">跟随默认<span class="text-muted-foreground">（{{ labelOf(defaultProfile) }}）</span></span>
            </CommandItem>
            <CommandItem v-for="p in profiles" :key="p.id" :value="`profile:${p.id}`" :data-checked="p.id === account.profile" @select="choose(p.id)">
              <span class="min-w-0 truncate">{{ p.label }}</span>
            </CommandItem>
          </CommandGroup>
        </CommandList>
      </Command>
      <p class="border-t px-3 py-2 text-xs text-muted-foreground">换画像后，上游会看到这个账号换了系统</p>
    </PopoverContent>
  </Popover>
</template>
