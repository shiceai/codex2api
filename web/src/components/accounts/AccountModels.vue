<script setup lang="ts">
import { computed, ref } from 'vue'
import { Check, Copy } from '@lucide/vue'
import type { Account } from '@/api/client'
import { copyText } from '@/lib/clipboard'
import { modelEntries, type ModelEntry } from '@/lib/models'
import { resultLabel } from '@/lib/usage'
import { fmtNum, fmtRemaining, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import DotBadge from '@/components/DotBadge.vue'

// 账号能用的模型（模型弹窗的正文）：按名称列出，每项是显示名、客户端里填的名字（旁边的图标复制）和上下文窗口；
// 冷却中的标出状态和恢复时间，正常的不标。
const props = defineProps<{ account: Pick<Account, 'models' | 'cooldowns'> }>()

const entries = computed(() => modelEntries(props.account.models))
const windows = computed(() => new Map((props.account.models ?? []).map((m) => [m.id, m.max_input_tokens])))

interface Status {
  label: string
  when: string
  title: string
}
function statusOf(e: ModelEntry): Status | null {
  const now = Date.now()
  const cooling = (props.account.cooldowns ?? []).filter((c) => c.model === e.id && c.until > now)
  if (!cooling.length) return null
  const until = Math.max(...cooling.map((c) => c.until))
  return {
    label: '冷却中',
    when: `${fmtRemaining(until)}后恢复`,
    title: cooling.map((c) => `${resultLabel(c.reason)}，到 ${fmtTime(c.until)}`).join('\n'),
  }
}
const statuses = computed(() => new Map(entries.value.map((e) => [e.id, statusOf(e)])))

// 上下文窗口的写法：1000000 写 1M，200000 写 200K。
function fmtWindow(n: number | undefined): string {
  if (!n) return ''
  if (n >= 1_000_000 && n % 1_000_000 === 0) return `${n / 1_000_000}M 上下文`
  if (n >= 1000 && n % 1000 === 0) return `${n / 1000}K 上下文`
  return `${fmtNum(n)} 上下文`
}

// 复制客户端里填的名字，图标变成对勾一会儿。
const copied = ref('')
async function copy(id: string) {
  if (!(await copyText(id))) return
  copied.value = id
  setTimeout(() => copied.value === id && (copied.value = ''), 1500)
}
</script>

<template>
  <p v-if="!entries.length" class="px-4 py-3 text-xs text-muted-foreground">还没有模型目录，同步后显示</p>
  <div v-else class="px-1.5 py-1.5 text-sm">
    <!-- 一项：第一行是显示名，状态在同一行靠右；第二行是客户端里填的名字、复制图标和上下文窗口 -->
    <div v-for="e in entries" :key="e.id" class="px-2 py-1.5">
      <div class="flex flex-wrap items-start justify-between gap-x-3 gap-y-1">
        <div class="min-w-0">{{ e.name }}</div>
        <template v-for="st in [statuses.get(e.id)]" :key="0">
          <div v-if="st" class="flex shrink-0 items-center gap-1.5 text-xs whitespace-nowrap text-muted-foreground" :title="st.title">
            <DotBadge tone="warning">{{ st.label }}</DotBadge>
            <span class="tabular-nums">{{ st.when }}</span>
          </div>
        </template>
      </div>
      <div class="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-1">
        <span class="text-xs wrap-anywhere text-muted-foreground">{{ e.id }}</span>
        <Button variant="ghost" size="icon-xs" class="-my-0.5 -ml-1 text-muted-foreground" :aria-label="`复制 ${e.id}`" @click="copy(e.id)">
          <Check v-if="copied === e.id" /><Copy v-else />
        </Button>
        <span v-if="windows.get(e.id)" class="rounded-sm bg-muted px-1.5 text-xs leading-5 text-muted-foreground">{{ fmtWindow(windows.get(e.id)) }}</span>
      </div>
    </div>
  </div>
</template>
