<script setup lang="ts">
import { ref } from 'vue'
import { api, type Account, type Proxy } from '@/api/client'
import { egressText } from '@/lib/proxy'
import { toastError } from '@/lib/toast'
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import AccountProxy from './AccountProxy.vue'

// 账号绑定的代理：显示代理名（见 AccountProxy，悬停出浅灰底），点击弹出可搜索的代理列表（shadcn Popover + Command），
// 选一个就立即改绑，也可以选直连。停用的代理不能选（选了账号也会暂停调度），先在代理页启用。
// 账号列表的代理列、手机卡片、账号详情共用。
const props = defineProps<{ account: Account; proxies: Proxy[] }>()
// class 等属性落到触发按钮上（Popover 根不渲染元素）。
defineOptions({ inheritAttrs: false })
const emit = defineEmits<{ changed: [] }>()
const open = ref(false)

const egress = (p: Proxy) => (p.check_error ? '测试失败' : egressText(p.egress_ip, p.egress_country) || '未测试')

async function choose(id: number) {
  open.value = false
  if (id === (props.account.proxy?.id ?? 0)) return
  try {
    await api.put(`/api/admin/accounts/${props.account.id}/proxy`, { proxy_id: id })
  } catch (e) {
    toastError(`改绑代理失败：${props.account.email}`, e)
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
        aria-label="改绑代理"
      >
        <AccountProxy :account="account" />
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-72 p-0">
      <Command>
        <CommandInput placeholder="搜索代理" />
        <CommandList>
          <CommandEmpty class="py-4 text-xs text-muted-foreground">没有匹配的代理</CommandEmpty>
          <CommandGroup>
            <CommandItem value="proxy:0" :data-checked="!account.proxy" @select="choose(0)">直连（不用代理）</CommandItem>
            <CommandItem
              v-for="p in proxies"
              :key="p.id"
              :value="`proxy:${p.id}`"
              :disabled="p.status !== 'enabled'"
              :data-checked="p.id === account.proxy?.id"
              @select="choose(p.id)"
            >
              <span class="min-w-0 truncate">
                {{ p.name }}<span class="text-muted-foreground"> · {{ p.status === 'enabled' ? egress(p) : '已停用' }}</span>
              </span>
            </CommandItem>
          </CommandGroup>
        </CommandList>
        <p class="border-t px-3 py-2 text-xs text-muted-foreground">请求都经它出网，连不上时不改直连。</p>
      </Command>
    </PopoverContent>
  </Popover>
</template>
