<script lang="ts">
// DetailField 是详情里的一行：值后面可以跟一段带颜色的补充（如被换的模型）和灰色补充（如账号 ID）；truncate 的行不折行，
// 超出截断、悬停看 title；copy 不为空时行尾有复制按钮。
export interface DetailField {
  label: string
  value: string
  extra?: string
  extraTone?: string
  muted?: string
  tone?: string
  mono?: boolean
  truncate?: boolean
  title?: string
  copy?: string
}
</script>

<script setup lang="ts">
import { ref } from 'vue'
import { Check, Copy } from '@lucide/vue'
import { copyText } from '@/lib/clipboard'
import { Button } from '@/components/ui/button'

// 用量详情里的字段列表：单列，标签固定宽、值占满剩下的宽度。默认插槽放在列表末尾，放自定义的行。
defineProps<{ fields: DetailField[] }>()

const copied = ref('')
async function copy(label: string, value: string) {
  if (!(await copyText(value))) return
  copied.value = label
  setTimeout(() => copied.value === label && (copied.value = ''), 1500)
}
</script>

<template>
  <dl class="space-y-2 text-sm">
    <div v-for="f in fields" :key="f.label" class="flex min-w-0 items-baseline gap-3">
      <dt class="w-20 shrink-0 text-muted-foreground sm:w-24">{{ f.label }}</dt>
      <!-- 有复制按钮的行值不撑满，按钮紧跟在值后面 -->
      <dd :class="['min-w-0', !f.copy && 'flex-1', f.truncate ? 'truncate' : 'wrap-anywhere', f.tone]" :title="f.title">
        <span :class="f.mono && 'font-mono text-xs'">{{ f.value }}</span>
        <span v-if="f.extra" :class="[f.value && 'ml-1.5', f.extraTone]">{{ f.extra }}</span>
        <span v-if="f.muted" :class="['text-muted-foreground', (f.value || f.extra) && 'ml-1.5']">{{ f.muted }}</span>
      </dd>
      <Button
        v-if="f.copy"
        variant="ghost"
        size="icon-xs"
        class="shrink-0 self-center text-muted-foreground"
        :aria-label="`复制${f.label}`"
        @click="copy(f.label, f.copy)"
      >
        <Check v-if="copied === f.label" /><Copy v-else />
      </Button>
    </div>
    <slot />
  </dl>
</template>
