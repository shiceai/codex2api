<script setup lang="ts">
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import { CircleCheck, CircleX, Info, TriangleAlert } from '@lucide/vue'
import type { OpsCheck } from '@/api/client'
import { checkLabel, levelText, opsChecks, sortChecks } from '@/lib/ops'
import { Button } from '@/components/ui/button'
import { Item, ItemActions, ItemContent, ItemDescription, ItemGroup, ItemMedia, ItemSeparator, ItemTitle } from '@/components/ui/item'

// 体检结果分两段：上段是要看的（错误、警告在前，提示在后），单列整行，名称和说明上下排，能去处理的右侧给"查看"；
// 下段是正常的，收成紧凑的网格（一行：绿勾、名称、灰色说明；单列时说明折行，多列时超长截断、悬停看全文）。
// 全部正常时只有下段。
// 结论用图标加颜色表示，读屏读结论文字。
const props = defineProps<{ checks: OpsCheck[] }>()
const attention = computed(() => sortChecks(props.checks.filter((c) => c.level !== 'ok')))
const normal = computed(() => props.checks.filter((c) => c.level === 'ok'))

const icons = { info: Info, warn: TriangleAlert, error: CircleX }
const colors = {
  info: 'text-sky-600 dark:text-sky-400',
  warn: 'text-amber-600 dark:text-amber-400',
  error: 'text-destructive',
}
</script>

<template>
  <div class="space-y-4">
    <ItemGroup v-if="attention.length" class="gap-0 overflow-hidden rounded-lg border has-data-[size=sm]:gap-0">
      <template v-for="(c, i) in attention" :key="c.id">
        <ItemSeparator v-if="i" class="my-0" />
        <Item size="sm" class="rounded-none px-4 py-3">
          <ItemMedia variant="icon">
            <component :is="icons[c.level as keyof typeof icons]" :class="colors[c.level as keyof typeof colors]" aria-hidden="true" />
          </ItemMedia>
          <ItemContent class="min-w-0">
            <ItemTitle>{{ checkLabel(c) }}<span class="sr-only">：{{ levelText[c.level] }}</span></ItemTitle>
            <ItemDescription class="line-clamp-none break-words">{{ c.detail }}</ItemDescription>
          </ItemContent>
          <ItemActions v-if="opsChecks[c.id]?.to">
            <Button variant="outline" size="sm" as-child>
              <RouterLink :to="opsChecks[c.id]!.to!">查看</RouterLink>
            </Button>
          </ItemActions>
        </Item>
      </template>
    </ItemGroup>

    <ul v-if="normal.length" class="grid gap-x-8 gap-y-2 @2xl/main:grid-cols-2 @5xl/main:grid-cols-3">
      <li v-for="c in normal" :key="c.id" class="flex min-w-0 items-start gap-2 text-[13px]">
        <CircleCheck class="mt-[3px] size-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" aria-hidden="true" />
        <span class="shrink-0">{{ checkLabel(c) }}<span class="sr-only">：{{ levelText.ok }}</span></span>
        <!-- 单列（手机）时折行显示全文；排成多列时截断，悬停看全文 -->
        <span class="min-w-0 break-words text-muted-foreground @2xl/main:truncate" :title="c.detail">{{ c.detail }}</span>
      </li>
    </ul>
  </div>
</template>
