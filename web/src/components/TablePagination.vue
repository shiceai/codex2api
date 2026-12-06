<script setup lang="ts">
import { computed, useId } from 'vue'
import { ChevronLeft, ChevronRight, ChevronsLeft, ChevronsRight } from '@lucide/vue'
import { pageSizes } from '@/lib/pagination'
import { fmtNum } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

// 分页栏（shadcn 数据表格的标准位置，表格下方）：左侧只放条数，右侧每页条数、页码、翻页；只有一页时也显示，按钮置灰。
// 手机上收起每页条数和首页、末页按钮。用量页（服务端分页）和账号、密钥、代理页（浏览器里分页）共用。
const props = withDefaults(defineProps<{ total: number; unit?: string; loading?: boolean }>(), { unit: '条', loading: false })
const page = defineModel<number>('page', { required: true })
const pageSize = defineModel<number>('pageSize', { required: true })

const pages = computed(() => Math.max(1, Math.ceil(props.total / pageSize.value)))
const labelId = useId()
function go(p: number) {
  const next = Math.min(Math.max(1, p), pages.value)
  if (next !== page.value) page.value = next
}
function setSize(v: unknown) {
  const n = Number(v)
  if (pageSizes.includes(n) && n !== pageSize.value) pageSize.value = n
}
</script>

<template>
  <div class="flex flex-wrap items-center justify-between gap-x-6 gap-y-2 text-sm">
    <div class="text-muted-foreground">
      共 <span class="tabular-nums">{{ fmtNum(total) }}</span> {{ unit }}
    </div>
    <div class="flex items-center gap-4 lg:gap-6">
      <div class="hidden items-center gap-2 sm:flex">
        <span :id="labelId">每页</span>
        <Select :model-value="pageSize" @update:model-value="setSize">
          <SelectTrigger size="sm" class="w-20" :aria-labelledby="labelId"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem v-for="n in pageSizes" :key="n" :value="n">{{ n }}</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <span class="tabular-nums">第 {{ page }} / {{ pages }} 页</span>
      <div class="flex items-center gap-1">
        <Button variant="outline" size="icon-sm" class="hidden sm:inline-flex" aria-label="第一页" :disabled="page <= 1 || loading" @click="go(1)">
          <ChevronsLeft />
        </Button>
        <Button variant="outline" size="icon-sm" aria-label="上一页" :disabled="page <= 1 || loading" @click="go(page - 1)">
          <ChevronLeft />
        </Button>
        <Button variant="outline" size="icon-sm" aria-label="下一页" :disabled="page >= pages || loading" @click="go(page + 1)">
          <ChevronRight />
        </Button>
        <Button variant="outline" size="icon-sm" class="hidden sm:inline-flex" aria-label="最后一页" :disabled="page >= pages || loading" @click="go(pages)">
          <ChevronsRight />
        </Button>
      </div>
    </div>
  </div>
</template>
