<script setup lang="ts">
import { computed, ref } from 'vue'
import { useElementSize } from '@vueuse/core'
import type { HourlyUsage } from '@/api/client'
import { fmtDuration, fmtNum, fmtTokens } from '@/lib/utils'

// 今日每小时的趋势图（横轴固定 0～23 点，概览传今天零点起的 24 个小时，还没到的小时留空，悬停显示"还没到"）：
//   - 请求：成功（下）、失败（上）叠成一根柱子；
//   - Token：普通输入、缓存读取、推理、输出叠成一根柱子，颜色和用量详情的 Token 构成条一致；
//   - 耗时：首字 P50、首字 P95、总耗时 P50 三条线（只算成功请求，首字是上游开始响应的时间），没有样本的小时断开。
// 柱段之间留 2px 底色缝，柱宽不超过 24px，顶端 4px 圆角、底端平直；线宽 2px。悬停或聚焦后按左右方向键逐小时查看。
// 图形对读屏隐藏，数据另附一份读屏可见的表格。
export type TrendMode = 'requests' | 'tokens' | 'latency'
const props = defineProps<{ buckets: HourlyUsage[]; mode: TrendMode }>()

interface Series {
  label: string
  value: (b: HourlyUsage) => number | undefined
  fill: string // 柱段的 fill 类
  stroke: string // 线的 stroke 类
  dot: string // 图例、提示框色块的 bg 类
}
// 类名写全，Tailwind 才扫描得到。
const seriesByMode: Record<TrendMode, Series[]> = {
  requests: [
    { label: '成功', value: (b) => b.requests - b.errors, fill: 'fill-chart-success', stroke: 'stroke-chart-success', dot: 'bg-chart-success' },
    { label: '失败', value: (b) => b.errors, fill: 'fill-chart-failure', stroke: 'stroke-chart-failure', dot: 'bg-chart-failure' },
  ],
  tokens: [
    { label: '普通输入', value: (b) => Math.max(0, b.prompt_tokens - b.cached_tokens), fill: 'fill-cat-1', stroke: 'stroke-cat-1', dot: 'bg-cat-1' },
    { label: '缓存读取', value: (b) => b.cached_tokens, fill: 'fill-cat-2', stroke: 'stroke-cat-2', dot: 'bg-cat-2' },
    { label: '推理', value: (b) => b.thoughts_tokens, fill: 'fill-cat-3', stroke: 'stroke-cat-3', dot: 'bg-cat-3' },
    { label: '输出', value: (b) => b.output_tokens, fill: 'fill-cat-4', stroke: 'stroke-cat-4', dot: 'bg-cat-4' },
  ],
  latency: [
    { label: '首字 P50', value: (b) => b.first_token_p50, fill: 'fill-cat-1', stroke: 'stroke-cat-1', dot: 'bg-cat-1' },
    { label: '首字 P95', value: (b) => b.first_token_p95, fill: 'fill-cat-2', stroke: 'stroke-cat-2', dot: 'bg-cat-2' },
    { label: '总耗时 P50', value: (b) => b.latency_p50, fill: 'fill-cat-3', stroke: 'stroke-cat-3', dot: 'bg-cat-3' },
  ],
}
const series = computed(() => seriesByMode[props.mode])
const lines = computed(() => props.mode === 'latency')
const fmt = computed(() => (props.mode === 'tokens' ? fmtTokens : props.mode === 'latency' ? fmtDuration : fmtNum))
const names: Record<TrendMode, string> = { requests: '请求数', tokens: 'Token', latency: '耗时' }

const box = ref<HTMLElement | null>(null)
const { width, height: boxH } = useElementSize(box)
// 高度随所在卡片拉伸（和旁边的卡片等高时填满），至少 200px。
const height = computed(() => Math.max(200, Math.round(boxH.value)))
const pad = { top: 8, right: 4, bottom: 24, left: 48 }
const plotH = computed(() => height.value - pad.top - pad.bottom)
const plotW = computed(() => Math.max(0, width.value - pad.left - pad.right))
const slot = computed(() => (props.buckets.length ? plotW.value / props.buckets.length : 0))
const barW = computed(() => Math.max(2, Math.min(24, slot.value * 0.6)))
const gap = 2

// 每小时的值：柱子是各段，线是各条线在这一小时的点（没有样本为 undefined）。
const values = computed(() => props.buckets.map((b) => series.value.map((s) => s.value(b))))
const peak = computed(() =>
  Math.max(0, ...values.value.map((vs) => (lines.value ? Math.max(0, ...vs.map((v) => v ?? 0)) : vs.reduce<number>((a, v) => a + (v ?? 0), 0)))),
)
const empty = computed(() => peak.value === 0)
const emptyText = computed(() =>
  props.mode === 'latency' ? '今天还没有成功请求' : props.mode === 'tokens' ? '今天还没有用 Token' : '今天还没有请求',
)

// y 轴：步长取 1、2、5 × 10ⁿ 且至少为 1，最多 4 格，顶端是步长的整数倍。
const scale = computed(() => {
  const max = Math.max(1, peak.value)
  const raw = max / 4
  const p = 10 ** Math.floor(Math.log10(raw))
  const step = Math.max(1, [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 10 * p)
  const top = Math.ceil(max / step) * step
  const ticks: number[] = []
  for (let v = 0; v <= top; v += step) ticks.push(v)
  return { top, ticks }
})
const y = (v: number) => pad.top + plotH.value - (v / scale.value.top) * plotH.value
// 非零的段至少 2px，避免小数值看不见。
const segH = (v: number) => (v > 0 ? Math.max(2, (v / scale.value.top) * plotH.value) : 0)
const cx = (i: number) => pad.left + slot.value * (i + 0.5)

// 顶端可选圆角、底端平直的柱段路径。
function colPath(x: number, top: number, w: number, h: number, round: boolean): string {
  const r = round ? Math.min(4, h, w / 2) : 0
  const bottom = top + h
  return `M${x},${bottom}V${top + r}A${r},${r} 0 0 1 ${x + r},${top}H${x + w - r}A${r},${r} 0 0 1 ${x + w},${top + r}V${bottom}Z`
}

// 柱子：每小时从下往上叠各段，段间留缝，只有最上面一段是圆角。
const bars = computed(() => {
  if (lines.value) return []
  return values.value.map((vs, i) => {
    const x = cx(i) - barW.value / 2
    const hs = vs.map((v) => segH(v ?? 0))
    let topIdx = -1
    hs.forEach((h, k) => {
      if (h > 0) topIdx = k
    })
    let bottom = pad.top + plotH.value
    return hs.flatMap((h, k) => {
      if (!h) return []
      const top = bottom - h
      const seg = { d: colPath(x, top, barW.value, h, k === topIdx), fill: series.value[k]!.fill }
      bottom = top - gap
      return [seg]
    })
  })
})

// 线：每条线按连续有样本的小时分段，没有样本的小时断开；孤立的点画成圆点，不然看不见。
const paths = computed(() => {
  if (!lines.value) return []
  return series.value.map((s, k) => {
    let d = ''
    const dots: { x: number; y: number }[] = []
    values.value.forEach((vs, i) => {
      const v = vs[k]
      if (v == null) return
      const prev = i > 0 ? values.value[i - 1]![k] : undefined
      const next = i + 1 < values.value.length ? values.value[i + 1]![k] : undefined
      d += `${prev == null ? 'M' : 'L'}${cx(i)},${y(v)}`
      if (prev == null && next == null) dots.push({ x: cx(i), y: y(v) })
    })
    return { d, dots, stroke: s.stroke, fill: s.fill }
  })
})

const pad2 = (n: number) => String(n).padStart(2, '0')
// x 轴每 6 个小时标一次（按本地时间整点）。
const xLabels = computed(() =>
  props.buckets.flatMap((b, i) => {
    const h = new Date(b.start).getHours()
    return h % 6 === 0 ? [{ x: cx(i), text: `${pad2(h)}:00` }] : []
  }),
)

// 现在的时间：随数据刷新（每次刷新换一份 buckets）重新取，用来区分已过去、进行中和还没到的小时。
const nowMs = computed(() => {
  void props.buckets
  return Date.now()
})
const isFuture = (i: number) => (props.buckets[i]?.start ?? 0) > nowMs.value
// 进行中的小时：现在落在哪一档；都还没到或都已过去时取最后一个已过去的。
const currentIdx = computed(() => {
  let last = -1
  props.buckets.forEach((b, i) => {
    if (b.start <= nowMs.value) last = i
  })
  return last
})

function rangeLabel(i: number): string {
  const h = new Date(props.buckets[i]!.start).getHours()
  const tail = i === currentIdx.value ? ' · 进行中' : isFuture(i) ? ' · 还没到' : ''
  return `${pad2(h)}:00–${pad2(h + 1)}:00${tail}`
}
const show = (v: number | undefined) => (v == null ? '—' : fmt.value(v))
// 读屏表格只列已经到了的小时，还没到的没有数据。
const pastBuckets = computed(() => props.buckets.flatMap((b, i) => (isFuture(i) ? [] : [{ b, i }])))

// 当前查看的小时：悬停或键盘选中。
const active = ref<number | null>(null)
const current = computed(() => (active.value == null ? null : props.buckets[active.value] ?? null))
// 提示框放在柱子右侧，靠右的几个小时放左侧，避免超出图表。
const tipStyle = computed(() => {
  if (active.value == null) return {}
  const center = cx(active.value)
  const right = active.value >= props.buckets.length * 0.6
  return right
    ? { right: `${width.value - center + barW.value / 2 + 8}px`, top: `${pad.top}px` }
    : { left: `${center + barW.value / 2 + 8}px`, top: `${pad.top}px` }
})

// 读屏播报：键盘切换小时时念出这一小时的数据。
const liveText = computed(() => {
  const i = active.value
  const b = current.value
  if (i == null || !b) return ''
  if (isFuture(i)) return rangeLabel(i)
  return `${rangeLabel(i)}，${series.value.map((s) => `${s.label} ${show(s.value(b))}`).join('，')}`
})

// 只有鼠标移出时收起提示；触屏点按后手指抬起也会触发离开，这时保留，点别处（失焦）再收起。
function onLeave(e: PointerEvent) {
  if (e.pointerType === 'mouse') active.value = null
}
// 聚焦时从进行中的小时开始看。
function onFocus() {
  if (active.value == null && props.buckets.length) active.value = Math.max(0, currentIdx.value)
}
function onKey(e: KeyboardEvent) {
  const n = props.buckets.length
  if (!n) return
  if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
    e.preventDefault()
    const cur = active.value ?? Math.max(0, currentIdx.value)
    active.value = Math.min(n - 1, Math.max(0, cur + (e.key === 'ArrowLeft' ? -1 : 1)))
  } else if (e.key === 'Escape') {
    active.value = null
  }
}
</script>

<template>
  <div class="flex min-h-0 flex-1 flex-col gap-3">
    <!-- 图例：色块和柱段形状一致；线用短线 -->
    <div class="flex flex-wrap items-center justify-end gap-x-4 gap-y-1 text-xs text-muted-foreground" aria-hidden="true">
      <span v-for="s in series" :key="s.label" class="inline-flex items-center gap-1.5">
        <span :class="[lines ? 'h-0.5 w-3 rounded-full' : 'size-2.5 rounded-[3px]', s.dot]" />{{ s.label }}
      </span>
    </div>

    <div
      ref="box"
      class="relative min-h-50 flex-1 rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      tabindex="0"
      role="group"
      :aria-label="`今日每小时${names[mode]}，聚焦后用左右方向键逐小时查看`"
      @keydown="onKey"
      @focus="onFocus"
      @blur="active = null"
      @pointerleave="onLeave"
    >
      <!-- svg 绝对定位，不参与撑高，高度只由卡片决定 -->
      <svg v-if="width" :width="width" :height="height" class="absolute inset-0 block" aria-hidden="true">
        <!-- 网格线和 y 轴刻度：1px 实线，尽量不抢眼 -->
        <g class="text-[11px] tabular-nums">
          <template v-for="t in scale.ticks" :key="t">
            <line :x1="pad.left" :x2="width - pad.right" :y1="y(t) + 0.5" :y2="y(t) + 0.5" class="stroke-border" />
            <text :x="pad.left - 8" :y="y(t)" text-anchor="end" dominant-baseline="middle" class="fill-muted-foreground">{{ fmt(t) }}</text>
          </template>
        </g>
        <!-- 当前查看的小时：整列浅底 -->
        <rect v-if="active != null" :x="pad.left + slot * active" :y="pad.top" :width="slot" :height="plotH" rx="4" class="fill-muted" />
        <g v-for="(segs, i) in bars" :key="i">
          <path v-for="(s, k) in segs" :key="k" :d="s.d" :class="s.fill" />
        </g>
        <g v-for="p in paths" :key="p.stroke">
          <path :d="p.d" fill="none" stroke-width="2" stroke-linejoin="round" stroke-linecap="round" :class="p.stroke" />
          <circle v-for="dot in p.dots" :key="dot.x" :cx="dot.x" :cy="dot.y" r="3" :class="p.fill" />
        </g>
        <!-- 线：当前查看的小时上各条线的点，外圈一圈底色和背景隔开 -->
        <template v-if="lines && active != null && !isFuture(active)">
          <template v-for="(s, k) in series" :key="s.label">
            <circle
              v-if="values[active]?.[k] != null"
              :cx="cx(active)"
              :cy="y(values[active]![k]!)"
              r="4"
              stroke-width="2"
              :class="[s.fill, 'stroke-background']"
            />
          </template>
        </template>
        <text
          v-for="l in xLabels"
          :key="l.x"
          :x="l.x"
          :y="height - 6"
          text-anchor="middle"
          class="fill-muted-foreground text-[11px] tabular-nums"
        >
          {{ l.text }}
        </text>
        <!-- 命中区域：每个小时整列，比柱子大，方便对准 -->
        <rect
          v-for="(_, i) in buckets"
          :key="`hit-${i}`"
          :x="pad.left + slot * i"
          :y="pad.top"
          :width="slot"
          :height="plotH"
          fill="transparent"
          @pointerenter="active = i"
        />
      </svg>

      <p v-if="empty" class="pointer-events-none absolute inset-x-0 top-1/2 -translate-y-1/2 text-center text-sm text-muted-foreground">
        {{ emptyText }}
      </p>

      <!-- 提示框：数值在前、名称在后，用色块标出对应的数据 -->
      <div
        v-if="current"
        class="pointer-events-none absolute z-10 min-w-36 rounded-lg border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md"
        :style="tipStyle"
        aria-hidden="true"
      >
        <div :class="['text-muted-foreground', !isFuture(active!) && 'mb-1.5']">{{ rangeLabel(active!) }}</div>
        <!-- 还没到的小时只显示时段 -->
        <div v-if="!isFuture(active!)" class="space-y-1 tabular-nums">
          <div v-for="s in [...series].reverse()" :key="s.label" class="flex items-center gap-2">
            <span :class="['h-0.5 w-3 rounded-full', s.dot]" />
            <span class="font-semibold">{{ show(s.value(current)) }}</span>
            <span class="text-muted-foreground">{{ s.label }}</span>
          </div>
          <div v-if="mode === 'requests'" class="flex items-center gap-2 border-t pt-1">
            <span class="w-3" />
            <span class="font-semibold">{{ fmtTokens(current.total_tokens) }}</span>
            <span class="text-muted-foreground">Token</span>
          </div>
        </div>
      </div>
    </div>

    <p class="sr-only" aria-live="polite">{{ liveText }}</p>
    <!-- 读屏用的数据表。sr-only 要放在外层 div 上：表格会把 height 当成最小高度，直接给 table 加 sr-only
         藏不住，24 行会撑到几百像素高，又是绝对定位，会把页面底部撑出一大段空白。 -->
    <div class="sr-only">
      <table>
        <caption>今日每小时{{ names[mode] }}</caption>
        <thead>
          <tr>
            <th>时间</th>
            <th v-for="s in series" :key="s.label">{{ s.label }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="{ b, i } in pastBuckets" :key="b.start">
            <td>{{ rangeLabel(i) }}</td>
            <td v-for="s in series" :key="s.label">{{ show(s.value(b)) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
