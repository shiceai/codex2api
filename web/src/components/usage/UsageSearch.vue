<script setup lang="ts">
import { ref, watch } from 'vue'
import { Search } from '@lucide/vue'
import { api, type Account, type ApiKey, type UsageModel } from '@/api/client'
import { MEASURE_KEY_ID, MEASURE_KEY_LABEL, PROBE_KEY_ID, PROBE_KEY_LABEL } from '@/lib/usage'
import { fmtNum } from '@/lib/utils'
import { Command, CommandGroup, CommandInput, CommandItem, CommandList } from '@/components/ui/command'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import UsageSearchRequestId from './UsageSearchRequestId.vue'

// 用量页的搜索：看起来是搜索框，点开是可搜索的候选列表（shadcn Popover + Command），按账号（邮箱、名称）、Key（名称、
// 前缀）、模型（用量里出现过的请求模型）分组；选中一个就加上对应的筛选（emit filter）。输入的内容也可以按请求 ID 查找
// （列表最后一项，没有匹配的候选时回车就是它）。候选在第一次点开时加载，模型按当前时间范围、每次点开都重新取。
const props = defineProps<{ since: number }>()
const emit = defineEmits<{
  filter: [dim: 'account' | 'apiKey' | 'model', id: number, value: string, label: string]
  requestId: [id: string]
}>()

const open = ref(false)
const accounts = ref<Pick<Account, 'id' | 'email' | 'name'>[]>([])
const keys = ref<Pick<ApiKey, 'id' | 'name' | 'prefix'>[]>([])
const models = ref<UsageModel[]>([])
const loaded = ref(false)
const error = ref('')

async function load() {
  error.value = ''
  try {
    const [m, a, k] = await Promise.all([
      api.get<{ models: UsageModel[] }>(`/api/admin/usage/models?since=${props.since}`),
      loaded.value ? null : api.get<{ accounts: Account[] }>('/api/admin/accounts'),
      loaded.value ? null : api.get<{ keys: ApiKey[] }>('/api/admin/keys'),
    ])
    models.value = m.models ?? []
    if (a && k) {
      accounts.value = (a.accounts ?? []).map(({ id, email, name }) => ({ id, email, name }))
      keys.value = [
        ...(k.keys ?? []).map(({ id, name, prefix }) => ({ id, name, prefix })),
        { id: PROBE_KEY_ID, name: PROBE_KEY_LABEL, prefix: '' },
        { id: MEASURE_KEY_ID, name: MEASURE_KEY_LABEL, prefix: '' },
      ]
      loaded.value = true
    }
  } catch (e) {
    error.value = (e as Error).message
  }
}
watch(open, (o) => o && load())

const keyLabel = (k: { name: string; prefix: string }) => k.name || `${k.prefix}…`
function choose(dim: 'account' | 'apiKey' | 'model', id: number, value: string, label: string) {
  open.value = false
  emit('filter', dim, id, value, label)
}
function findRequest(id: string) {
  open.value = false
  emit('requestId', id)
}
</script>

<template>
  <Popover v-model:open="open">
    <PopoverTrigger as-child>
      <button
        type="button"
        class="flex h-8 w-full min-w-0 cursor-pointer items-center gap-2 rounded-md border border-input bg-transparent px-2.5 text-left text-sm text-muted-foreground shadow-xs outline-none hover:bg-muted/50 focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 dark:bg-input/30"
      >
        <Search class="size-4 shrink-0" />
        <span class="truncate">搜索账号、Key、模型或请求 ID</span>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-(--reka-popover-trigger-width) min-w-72 p-0">
      <Command>
        <CommandInput placeholder="邮箱、Key 名称、模型或请求 ID" />
        <CommandList class="max-h-80">
          <p v-if="error" class="px-3 py-2 text-xs text-destructive">候选加载失败：{{ error }}</p>
          <CommandGroup v-if="accounts.length" heading="账号">
            <CommandItem v-for="a in accounts" :key="a.id" :value="`account:${a.id}`" @select="choose('account', a.id, '', a.email)">
              <span class="min-w-0 truncate">{{ a.email }}</span>
              <span v-if="a.name && a.name !== a.email" class="ml-auto min-w-0 shrink truncate text-xs text-muted-foreground">{{ a.name }}</span>
            </CommandItem>
          </CommandGroup>
          <CommandGroup v-if="keys.length" heading="Key">
            <CommandItem v-for="k in keys" :key="k.id" :value="`key:${k.id}`" @select="choose('apiKey', k.id, '', keyLabel(k))">
              <span class="min-w-0 truncate">{{ keyLabel(k) }}</span>
              <span v-if="k.name && k.prefix" class="ml-auto shrink-0 font-mono text-xs text-muted-foreground">{{ k.prefix }}…</span>
            </CommandItem>
          </CommandGroup>
          <CommandGroup v-if="models.length" heading="模型">
            <CommandItem v-for="m in models" :key="m.model" :value="`model:${m.model}`" @select="choose('model', 0, m.model, m.model)">
              <span class="min-w-0 truncate">{{ m.model }}</span>
              <span class="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">{{ fmtNum(m.requests) }} 次</span>
            </CommandItem>
          </CommandGroup>
          <UsageSearchRequestId @select="findRequest" />
        </CommandList>
      </Command>
    </PopoverContent>
  </Popover>
</template>
