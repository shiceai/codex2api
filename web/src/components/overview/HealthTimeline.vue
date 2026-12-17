<script setup lang="ts">
import { computed, ref } from 'vue'
import { useElementSize } from '@vueuse/core'
import type { HealthBucket } from '@/api/client'
import { fmtDuration, fmtNum } from '@/lib/utils'
import { fmtTokRate } from '@/lib/usage'
import { Badge } from '@/components/ui/badge'
import { Popover, PopoverAnchor, PopoverContent } from '@/components/ui/popover'

// 请求健康时间线：今日每 15 分钟一格（96 格），按这一格的可用率着色。可用率 = 成功 /（成功 + 上游错误 + 本地错误），
// 调用方自己造成的失败（请求本身有错、客户端断开、被 Key 或过滤规则拦下等）不算。够宽时一行 96 格，
// 窄时（每格不到 5px）折成 4 行、每行 6 小时。悬停、点按或聚焦后用方向键逐格查看。
const props = defineProps<{ buckets: HealthBucket[] }>()

type Level = 'ok' | 'warn' | 'bad' | 'idle' | 'future'
// 阈值：全部成功或 99% 以上正常；90% 以上有失败；更低是失败较多。
function level(b: HealthBucket, future: boolean): Level {
  if (future) return 'future'
  const valid = b.success + b.upstream + b.local
  if (!valid) return 'idle'
  const r = b.success / valid
  return r >= 0.99 ? 'ok' : r >= 0.9 ? 'warn' : 'bad'
}
const cellClass: Record<Level, string> = {
  ok: 'bg-status-good',
  warn: 'bg-chart-warning',
  bad: 'bg-chart-failure',
  idle: 'bg-muted-foreground/20',
  future: 'bg-muted-foreground/8',
}
const legend: { level: Level; label: string }[] = [
  { level: 'ok', label: '正常' },
  { level: 'warn', label: '有失败' },
  { level: 'bad', label: '失败较多' },
  { level: 'idle', label: '没有请求' },
]

// 现在的时间：随数据刷新重新取。
const nowMs = computed(() => {
  void props.buckets
  return Date.now()
})
const cells = computed(() => props.buckets.map((b) => ({ b, level: level(b, b.start > nowMs.value) })))

// 今日可用率：已经到了的格子合计。
const availability = computed(() => {
  let ok = 0
  let valid = 0
  for (const b of props.buckets) {
    ok += b.success
    valid += b.success + b.upstream + b.local
  }
  return valid ? ok / valid : null
})
function fmtRate(r: number): string {
  const v = r * 100
  return v === 100 ? '100%' : `${Math.floor(v * 10) / 10}%`
}

const box = ref<HTMLElement | null>(null)
const { width } = useElementSize(box)
// 每格不到 5px 时折成 4 行。
const rows = computed(() => (width.value && width.value / Math.max(1, props.buckets.length) < 5 ? 4 : 1))
const perRow = computed(() => Math.ceil(props.buckets.length / rows.value))
const grid = computed(() => Array.from({ length: rows.value }, (_, r) => cells.value.slice(r * perRow.value, (r + 1) * perRow.value)))

const pad2 = (n: number) => String(n).padStart(2, '0')
function timeOf(ms: number): string {
  const d = new Date(ms)
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}
function rangeLabel(b: HealthBucket): string {
  return `${timeOf(b.start)}–${timeOf(b.start + 15 * 60_000)}`
}

// 当前查看的格子：悬停、点按或键盘选中。
const active = ref<number | null>(null)
const current = computed(() => (active.value == null ? null : cells.value[active.value] ?? null))
// 悬停框的锚点：当前格子。
const anchorEl = computed(() => {
  const i = active.value
  return (i == null ? null : box.value?.querySelector<HTMLElement>(`[data-cell="${i}"]`)) ?? undefined
})
// 点按别的格子不算点到外面：换格子，悬停框不关。
function onOutside(e: Event) {
  if (e.target instanceof Node && box.value?.contains(e.target)) e.preventDefault()
}
const levelText: Record<Level, string> = { ok: '正常', warn: '有失败', bad: '失败较多', idle: '没有请求', future: '还没到' }
const validOf = (b: HealthBucket) => b.success + b.upstream + b.local
const cellRate = (b: HealthBucket) => (validOf(b) ? fmtRate(b.success / validOf(b)) : '—')
const cellWidth = (b: HealthBucket) => `${validOf(b) ? (b.success / validOf(b)) * 100 : 0}%`
function countsOf(b: HealthBucket) {
  return [
    { label: '成功', value: b.success, dot: 'bg-status-good', bad: false },
    { label: '上游错误', value: b.upstream, dot: 'bg-chart-failure', bad: true },
    { label: '本地错误', value: b.local, dot: 'bg-cat-2', bad: true },
    { label: '调用方原因', value: b.caller, dot: 'bg-muted-foreground/50', bad: false },
  ]
}
const liveText = computed(() => {
  const c = current.value
  if (!c) return ''
  if (c.level === 'future') return `${rangeLabel(c.b)}，还没到`
  return `${rangeLabel(c.b)}，成功 ${c.b.success}，上游错误 ${c.b.upstream}，本地错误 ${c.b.local}，调用方原因 ${c.b.caller}`
})

function onLeave(e: PointerEvent) {
  if (e.pointerType === 'mouse') active.value = null
}
// 聚焦时从现在所在的格子开始看。
function onFocus() {
  if (active.value != null) return
  let i = 0
  cells.value.forEach((c, k) => {
    if (c.level !== 'future') i = k
  })
  active.value = i
}
function onKey(e: KeyboardEvent) {
  const n = cells.value.length
  if (!n) return
  const cur = active.value ?? 0
  const moves: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -perRow.value, ArrowDown: perRow.value }
  if (e.key in moves) {
    e.preventDefault()
    active.value = Math.min(n - 1, Math.max(0, cur + moves[e.key]!))
  } else if (e.key === 'Escape') {
    active.value = null
  }
}
</script>

<template>
  <div class="space-y-3">
    <div
      ref="box"
      class="relative space-y-1.5 rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      tabindex="0"
      role="group"
      aria-label="今日每 15 分钟的请求健康，聚焦后用方向键逐格查看"
      @keydown="onKey"
      @focus="onFocus"
      @blur="active = null"
      @pointerleave="onLeave"
    >
      <div v-for="(row, r) in grid" :key="r" class="flex items-center gap-2">
        <!-- 折行时每行开头标出时间 -->
        <span v-if="rows > 1" class="w-9 shrink-0 text-[11px] text-muted-foreground tabular-nums">{{ row[0] ? timeOf(row[0].b.start) : '' }}</span>
        <div class="grid h-7 flex-1 gap-0.5" :style="{ gridTemplateColumns: `repeat(${perRow}, minmax(0, 1fr))` }">
          <div
            v-for="(c, k) in row"
            :key="c.b.start"
            :data-cell="r * perRow + k"
            :class="['rounded-[2px] transition-opacity', cellClass[c.level], active != null && active !== r * perRow + k && 'opacity-60']"
            @pointerenter="active = r * perRow + k"
          />
        </div>
      </div>
      <!-- 一行时在下面标 0、6、12、18 点 -->
      <div v-if="rows === 1 && buckets.length" class="relative h-4 text-[11px] text-muted-foreground tabular-nums" aria-hidden="true">
        <span
          v-for="h in [0, 6, 12, 18]"
          :key="h"
          class="absolute -translate-x-1/2 first:translate-x-0"
          :style="{ left: `${(h * 4 * 100) / buckets.length}%` }"
        >
          {{ pad2(h) }}:00
        </span>
        <span class="absolute right-0">24:00</span>
      </div>

      <!-- 悬停框：Popover 挂到页面最外层，不被卡片裁掉；锚在当前格子上，放不下时自动换方向。只展示、不抢焦点，
           点别的格子不关（在格子上点按换格子），点别处或按 Esc 关。 -->
      <Popover :open="current != null" :modal="false" @update:open="(v) => !v && (active = null)">
        <PopoverAnchor :reference="anchorEl" />
        <PopoverContent
          v-if="current"
          side="top"
          :side-offset="8"
          :collision-padding="8"
          class="pointer-events-none w-64 gap-0 p-3"
          aria-hidden="true"
          @open-auto-focus.prevent
          @close-auto-focus.prevent
          @interact-outside="onOutside"
        >
          <div class="flex items-center justify-between gap-3">
            <span class="font-semibold tabular-nums">{{ rangeLabel(current.b) }}</span>
            <Badge variant="outline" class="gap-1.5"><span :class="['size-1.5 rounded-full', cellClass[current.level]]" />{{ levelText[current.level] }}</Badge>
          </div>
          <template v-if="current.level !== 'future'">
            <div class="mt-3 flex items-end justify-between gap-3">
              <div>
                <div class="text-xs text-muted-foreground">可用率</div>
                <div class="text-2xl leading-tight font-semibold tabular-nums">{{ cellRate(current.b) }}</div>
              </div>
              <div class="text-right">
                <div class="text-xs text-muted-foreground">有效请求</div>
                <div class="text-base font-semibold tabular-nums">{{ fmtNum(validOf(current.b)) }}</div>
              </div>
            </div>
            <div class="mt-2 h-1.5 overflow-hidden rounded-full bg-muted">
              <div :class="['h-full rounded-full', cellClass[current.level]]" :style="{ width: cellWidth(current.b) }" />
            </div>
            <div class="mt-3 grid grid-cols-2 gap-1.5 text-xs">
              <div v-for="r in countsOf(current.b)" :key="r.label" class="flex items-center gap-1.5 rounded-md bg-muted/60 px-2 py-1.5">
                <span :class="['size-1.5 shrink-0 rounded-full', r.dot]" />
                <span class="text-muted-foreground">{{ r.label }}</span>
                <span :class="['ml-auto font-semibold tabular-nums', r.value && r.bad && 'text-destructive']">{{ fmtNum(r.value) }}</span>
              </div>
            </div>
            <div v-if="current.b.first_token_avg != null" class="mt-1.5 flex items-center justify-between rounded-md bg-muted/60 px-2 py-1.5 text-xs">
              <span class="text-muted-foreground">平均首字</span>
              <span class="font-semibold tabular-nums">{{ fmtDuration(current.b.first_token_avg) }}</span>
            </div>
            <div v-if="current.b.rate_avg != null" class="mt-1.5 flex items-center justify-between rounded-md bg-muted/60 px-2 py-1.5 text-xs">
              <span class="text-muted-foreground">平均速率</span>
              <span class="font-semibold tabular-nums">{{ fmtTokRate(current.b.rate_avg) }}</span>
            </div>
            <p class="mt-2 text-[11px] text-muted-foreground">调用方原因不算进可用率</p>
          </template>
        </PopoverContent>
      </Popover>
    </div>

    <div class="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground" aria-hidden="true">
      <span v-for="l in legend" :key="l.level" class="inline-flex items-center gap-1.5">
        <span :class="['size-2.5 rounded-[2px]', cellClass[l.level]]" />{{ l.label }}
      </span>
    </div>

    <p class="sr-only" aria-live="polite">{{ liveText }}</p>
    <p class="sr-only">今日可用率 {{ availability == null ? '暂无' : fmtRate(availability) }}</p>
  </div>
</template>
