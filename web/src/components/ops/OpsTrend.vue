<script setup lang="ts">
import { computed, ref } from 'vue'
import { useElementSize } from '@vueuse/core'
import { fmtShortTime } from '@/lib/utils'

// 运维页最近一小时的折线图：横轴固定最近 windowMs（右端是最新一次采样），没有数据的一段留空；读不到的点（null）断开。
// 线 2px、圆角连接，网格和坐标轴用浅色。悬停或聚焦后按左右方向键查看某一时刻，竖线标出位置、提示框列出各条线的值。
// 两条以上有图例（名称 + 线色），只有一条时由卡片标题说明。图形对读屏隐藏，另附一句最新值的说明。
const props = defineProps<{
  points: { at: number; values: (number | null)[] }[]
  // color 是 CSS 颜色（如 var(--cat-1)），用在线、点和图例上。
  series: { label: string; color: string }[]
  // 纵轴按数据最大值取整，max 是上限（百分比给 100），minTop 是最小的顶（数据很小时不把起伏放大成满屏）。
  max?: number
  minTop?: number
  format: (v: number) => string
  // tick 是纵轴刻度的写法，不给时同 format。
  tick?: (v: number) => string
  label: string
  windowMs: number
}>()

const box = ref<HTMLElement | null>(null)
const { width } = useElementSize(box)
const height = 160
const pad = { top: 8, right: 8, bottom: 22, left: 52 }
const plotH = height - pad.top - pad.bottom
const plotW = computed(() => Math.max(0, width.value - pad.left - pad.right))

const end = computed(() => props.points.at(-1)?.at ?? Date.now())
const start = computed(() => end.value - props.windowMs)
const x = (at: number) => pad.left + ((at - start.value) / props.windowMs) * plotW.value

// 纵轴：数据最大值（至少 minTop）往上凑到步长的整数倍，步长取 1、2、5 × 10ⁿ，最多 4 格；超过 max 时顶就是 max。
const scale = computed(() => {
  const all = props.points.flatMap((p) => p.values.filter((v): v is number => v != null))
  const max = Math.max(props.minTop ?? 1, ...all)
  const raw = max / 4
  const p = 10 ** Math.floor(Math.log10(raw))
  const step = [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 10 * p
  let top = Math.ceil(max / step) * step
  const ticks: number[] = []
  for (let v = 0; v <= top + step / 2; v += step) ticks.push(v)
  if (props.max != null && top > props.max) {
    top = props.max
    return { top, ticks: [...ticks.filter((t) => t < top), top] }
  }
  return { top, ticks }
})
const y = (v: number) => pad.top + plotH - (Math.min(v, scale.value.top) / scale.value.top) * plotH

// 每条线的路径：遇到 null 断开，另起一段。
const paths = computed(() =>
  props.series.map((_, si) => {
    let d = ''
    let pen = false
    for (const p of props.points) {
      const v = p.values[si]
      if (v == null) {
        pen = false
        continue
      }
      d += `${pen ? 'L' : 'M'}${x(p.at).toFixed(1)},${y(v).toFixed(1)}`
      pen = true
    }
    return d
  }),
)

const pad2 = (n: number) => String(n).padStart(2, '0')
const clock = (ms: number) => {
  const d = new Date(ms)
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}
// 横轴标开头、中间、结尾三个时刻。
const xLabels = computed(() =>
  [0, 0.5, 1].map((f) => ({ x: pad.left + f * plotW.value, text: clock(start.value + f * props.windowMs), anchor: f === 0 ? 'start' : f === 1 ? 'end' : 'middle' })),
)

const active = ref<number | null>(null)
const current = computed(() => (active.value == null ? null : (props.points[active.value] ?? null)))

// 指针位置换成最近的点。
function onMove(e: PointerEvent) {
  const n = props.points.length
  if (!n || !box.value) return
  const px = e.clientX - box.value.getBoundingClientRect().left
  let best = 0
  let bestD = Infinity
  props.points.forEach((p, i) => {
    const d = Math.abs(x(p.at) - px)
    if (d < bestD) {
      best = i
      bestD = d
    }
  })
  active.value = best
}
function onLeave(e: PointerEvent) {
  if (e.pointerType === 'mouse') active.value = null
}
function onKey(e: KeyboardEvent) {
  const n = props.points.length
  if (!n) return
  if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
    e.preventDefault()
    const cur = active.value ?? n - 1
    active.value = Math.min(n - 1, Math.max(0, cur + (e.key === 'ArrowLeft' ? -1 : 1)))
  } else if (e.key === 'Escape') {
    active.value = null
  }
}

const fmt = (v: number | null | undefined) => (v == null ? '不可用' : props.format(v))
// 提示框在竖线右侧，靠右时放左侧。
const tipStyle = computed(() => {
  const p = current.value
  if (!p) return {}
  const cx = x(p.at)
  return cx > width.value * 0.6 ? { right: `${width.value - cx + 10}px`, top: `${pad.top}px` } : { left: `${cx + 10}px`, top: `${pad.top}px` }
})

// 读屏：平时是最新一个点的值（不播报，页面每 15 秒刷新）；键盘切换时播报当前点。
const pointText = (p: { at: number; values: (number | null)[] }) =>
  `${fmtShortTime(p.at)}：` + props.series.map((s, i) => `${s.label} ${fmt(p.values[i])}`).join('，')
const summary = computed(() => {
  const p = props.points.at(-1)
  return p ? `${props.label}，最新 ${pointText(p)}` : `${props.label}：还没有数据`
})
const liveText = computed(() => (current.value ? pointText(current.value) : ''))
</script>

<template>
  <div class="space-y-2">
    <div v-if="series.length > 1" class="flex items-center justify-end gap-4 text-xs text-muted-foreground" aria-hidden="true">
      <span v-for="s in series" :key="s.label" class="inline-flex items-center gap-1.5">
        <span class="h-0.5 w-3 rounded-full" :style="{ background: s.color }" />{{ s.label }}
      </span>
    </div>
    <div
      ref="box"
      class="relative rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      :style="{ height: `${height}px` }"
      tabindex="0"
      role="group"
      :aria-label="`${label}，聚焦后用左右方向键逐个时刻查看`"
      @keydown="onKey"
      @blur="active = null"
      @pointermove="onMove"
      @pointerdown="onMove"
      @pointerleave="onLeave"
    >
      <svg v-if="width" :width="width" :height="height" class="block" aria-hidden="true">
        <g class="text-[11px] tabular-nums">
          <template v-for="t in scale.ticks" :key="t">
            <line :x1="pad.left" :x2="width - pad.right" :y1="y(t) + 0.5" :y2="y(t) + 0.5" class="stroke-border" />
            <text :x="pad.left - 8" :y="y(t)" text-anchor="end" dominant-baseline="middle" class="fill-muted-foreground">{{ (tick ?? format)(t) }}</text>
          </template>
          <text v-for="l in xLabels" :key="l.text + l.anchor" :x="l.x" :y="height - 6" :text-anchor="l.anchor" class="fill-muted-foreground">
            {{ l.text }}
          </text>
        </g>
        <line v-if="current" :x1="x(current.at)" :x2="x(current.at)" :y1="pad.top" :y2="pad.top + plotH" class="stroke-muted-foreground/40" />
        <path
          v-for="(d, i) in paths"
          :key="i"
          :d="d"
          fill="none"
          stroke-width="2"
          stroke-linejoin="round"
          stroke-linecap="round"
          :style="{ stroke: series[i]!.color }"
        />
        <!-- 当前时刻的点：外面一圈底色，压在线上也看得清 -->
        <template v-if="current">
          <template v-for="(s, i) in series" :key="s.label">
            <circle
              v-if="current.values[i] != null"
              :cx="x(current.at)"
              :cy="y(current.values[i]!)"
              r="4"
              stroke-width="2"
              class="stroke-background"
              :style="{ fill: s.color }"
            />
          </template>
        </template>
      </svg>
      <p v-if="!points.length" class="pointer-events-none absolute inset-x-0 top-1/2 -translate-y-1/2 text-center text-sm text-muted-foreground">
        还没有数据
      </p>
      <div
        v-if="current"
        class="pointer-events-none absolute z-10 min-w-32 space-y-1 rounded-md border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md"
        :style="tipStyle"
      >
        <div class="text-muted-foreground tabular-nums">{{ fmtShortTime(current.at) }}</div>
        <div v-for="(s, i) in series" :key="s.label" class="flex items-center justify-between gap-4">
          <span class="inline-flex items-center gap-1.5"><span class="h-0.5 w-3 rounded-full" :style="{ background: s.color }" />{{ s.label }}</span>
          <span class="tabular-nums">{{ fmt(current.values[i]) }}</span>
        </div>
      </div>
      <span class="sr-only">{{ summary }}</span>
      <span class="sr-only" aria-live="polite">{{ liveText }}</span>
    </div>
  </div>
</template>
