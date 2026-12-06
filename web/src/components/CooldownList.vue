<script setup lang="ts">
import { computed, ref } from 'vue'
import { ChevronRight } from '@lucide/vue'
import type { Account } from '@/api/client'
import { cooldownGroups } from '@/lib/models'
import { resultLabel } from '@/lib/usage'
import { cn, fmtRemaining, fmtTime } from '@/lib/utils'

// 账号的冷却列表：每个对外模型一行（分档的家族合成一项，只有部分档位在冷却时写出哪几档），写原因和剩余时间，悬停看各模型
// ID 的明细；内部模型合成最后一行，点开才列出。冷却徽章的弹出层和账号详情共用。
const props = defineProps<{ account: Pick<Account, 'models' | 'cooldowns'> }>()

const groups = computed(() => cooldownGroups(props.account))
const showInternal = ref(false)
const reasonText = (reasons: string[]) => reasons.map(resultLabel).join('、')
const detailText = (details: { model: string; reason: string; until: number }[]) =>
  details.map((c) => `${c.model}：${resultLabel(c.reason)}，到 ${fmtTime(c.until)}`).join('\n')
</script>

<template>
  <table class="w-full text-xs">
    <tbody>
      <tr v-for="e in groups.listed" :key="e.id" class="border-b last:border-0" :title="detailText(e.details)">
        <td class="py-1.5 pr-4 pl-3">
          {{ e.name }}<span v-if="e.tiers.length" class="text-muted-foreground"> · {{ e.tiers.join('、') }}</span>
        </td>
        <td class="py-1.5 pr-4 whitespace-nowrap text-muted-foreground">{{ reasonText(e.reasons) }}</td>
        <td class="py-1.5 pr-3 text-right whitespace-nowrap tabular-nums">剩 {{ fmtRemaining(e.until) }}</td>
      </tr>
      <template v-if="groups.internal.length">
        <tr class="border-b last:border-0">
          <td colspan="3" class="p-0">
            <button
              type="button"
              class="flex w-full items-center gap-1 px-2.5 py-1.5 text-left text-muted-foreground outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
              :aria-expanded="showInternal"
              @click="showInternal = !showInternal"
            >
              <ChevronRight :class="cn('size-3.5 shrink-0 transition-transform', showInternal && 'rotate-90')" />
              另有 {{ groups.internal.length }} 个内部模型
            </button>
          </td>
        </tr>
        <template v-if="showInternal">
          <tr v-for="c in groups.internal" :key="c.model" class="border-b text-muted-foreground last:border-0">
            <td class="py-1.5 pr-4 pl-7.5 wrap-anywhere">{{ c.model }}</td>
            <td class="py-1.5 pr-4 whitespace-nowrap">{{ resultLabel(c.reason) }}</td>
            <td class="py-1.5 pr-3 text-right whitespace-nowrap tabular-nums" :title="`到 ${fmtTime(c.until)}`">剩 {{ fmtRemaining(c.until) }}</td>
          </tr>
        </template>
      </template>
    </tbody>
  </table>
</template>
