<script setup lang="ts">
import { computed, ref } from 'vue'
import { useElementSize } from '@vueuse/core'
import type { TrafficDay } from '@/api/client'
import { fmtTraffic } from '@/lib/utils'

// 代理每天的流量：下行（下）、上行（上）叠成一根柱子，最后一根是今天。画法同概览的趋势图：段间留 2px 底色缝，
// 柱宽不超过 16px，顶端 4px 圆角；悬停或聚焦后按左右方向键逐天查看。图形对读屏隐藏，数据另附一份读屏可见的表格。
const props = defineProps<{ days: TrafficDay[] }>()

// 类名写全，Tailwind 才扫描得到。
const series = [
  { label: '下行', value: (d: TrafficDay) => d.down, fill: 'fill-cat-1', dot: 'bg-cat-1' },
  { label: '上行', value: (d: TrafficDay) => d.up, fill: 'fill-cat-2', dot: 'bg-cat-2' },
]

const box = ref<HTMLElement | null>(null)
const { width } = useElementSize(box)
const height = 180
const pad = { top: 8, right: 4, bottom: 24, left: 56 }
const plotH = height - pad.top - pad.bottom
const plotW = computed(() => Math.max(0, width.value - pad.left - pad.right))
const slot = computed(() => (props.days.length ? plotW.value / props.days.length : 0))
const barW = computed(() => Math.max(2, Math.min(16, slot.value * 0.6)))
const gap = 2

const peak = computed(() => Math.max(0, ...props.days.map((d) => d.up + d.down)))

// y 轴：先按最大值选单位（1024 进位），再在这个单位下取 1、2、5 × 10ⁿ 的步长，最多 4 格。
const units = ['B', 'KB', 'MB', 'GB', 'TB']
const scale = computed(() => {
  const max = Math.max(1, peak.value)
  const k = Math.min(units.length - 1, Math.max(0, Math.floor(Math.log(max) / Math.log(1024))))
  const unit = 1024 ** k
  const raw = max / unit / 4
  const p = 10 ** Math.floor(Math.log10(raw))
  let step = [1, 2, 5, 10].map((m) => m * p).find((s) => s >= raw) ?? 10 * p
  if (k === 0) step = Math.max(1, step)
  const n = Math.ceil(max / unit / step)
  const ticks = Array.from({ length: n + 1 }, (_, i) => ({ bytes: i * step * unit, text: i ? `${+(i * step).toFixed(2)} ${units[k]}` : '0' }))
  return { top: n * step * unit, ticks }
})
const y = (v: number) => pad.top + plotH - (v / scale.value.top) * plotH
// 非零的段至少 2px，避免小数值看不见。
const segH = (v: number) => (v > 0 ? Math.max(2, (v / scale.value.top) * plotH) : 0)
const cx = (i: number) => pad.left + slot.value * (i + 0.5)

// 顶端可选圆角、底端平直的柱段路径。
function colPath(x: number, top: number, w: number, h: number, round: boolean): string {
  const r = round ? Math.min(4, h, w / 2) : 0
  const bottom = top + h
  return `M${x},${bottom}V${top + r}A${r},${r} 0 0 1 ${x + r},${top}H${x + w - r}A${r},${r} 0 0 1 ${x + w},${top + r}V${bottom}Z`
}

const bars = computed(() =>
  props.days.map((d, i) => {
    const x = cx(i) - barW.value / 2
    const hs = series.map((s) => segH(s.value(d)))
    let topIdx = -1
    hs.forEach((h, k) => {
      if (h > 0) topIdx = k
    })
    let bottom = pad.top + plotH
    return hs.flatMap((h, k) => {
      if (!h) return []
      const top = bottom - h
      const seg = { d: colPath(x, top, barW.value, h, k === topIdx), fill: series[k]!.fill }
      bottom = top - gap
      return [seg]
    })
  }),
)

const dateText = (ms: number) => {
  const d = new Date(ms)
  return `${d.getMonth() + 1}/${d.getDate()}`
}
// x 轴从今天往前每 7 天标一次；今天在最右，和柱子右边对齐，不超出图表。
const xLabels = computed(() => {
  const last = props.days.length - 1
  return props.days.flatMap((d, i) => {
    if ((last - i) % 7 !== 0) return []
    return [i === last ? { x: cx(i) + barW.value / 2, text: dateText(d.start), anchor: 'end' } : { x: cx(i), text: dateText(d.start), anchor: 'middle' }]
  })
})
function dayLabel(i: number): string {
  const d = new Date(props.days[i]!.start)
  return `${d.getMonth() + 1}月${d.getDate()}日${i === props.days.length - 1 ? ' · 今天' : ''}`
}

const active = ref<number | null>(null)
const current = computed(() => (active.value == null ? null : (props.days[active.value] ?? null)))
const tipStyle = computed(() => {
  if (active.value == null) return {}
  const center = cx(active.value)
  return active.value >= props.days.length * 0.6
    ? { right: `${width.value - center + barW.value / 2 + 8}px`, top: `${pad.top}px` }
    : { left: `${center + barW.value / 2 + 8}px`, top: `${pad.top}px` }
})
const liveText = computed(() => {
  const i = active.value
  const d = current.value
  if (i == null || !d) return ''
  return `${dayLabel(i)}，下行 ${fmtTraffic(d.down)}，上行 ${fmtTraffic(d.up)}`
})
function onLeave(e: PointerEvent) {
  if (e.pointerType === 'mouse') active.value = null
}
function onFocus() {
  if (active.value == null && props.days.length) active.value = props.days.length - 1
}
function onKey(e: KeyboardEvent) {
  const n = props.days.length
  if (!n) return
  if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
    e.preventDefault()
    const cur = active.value ?? n - 1
    active.value = Math.min(n - 1, Math.max(0, cur + (e.key === 'ArrowLeft' ? -1 : 1)))
  } else if (e.key === 'Escape') {
    active.value = null
  }
}
</script>

<template>
  <div class="space-y-3">
    <div class="flex items-center justify-between gap-3">
      <h3 class="text-sm font-semibold">近 {{ days.length }} 天</h3>
      <div class="flex items-center gap-x-4 text-xs text-muted-foreground" aria-hidden="true">
        <span v-for="s in series" :key="s.label" class="inline-flex items-center gap-1.5">
          <span :class="['size-2.5 rounded-[3px]', s.dot]" />{{ s.label }}
        </span>
      </div>
    </div>
    <div
      ref="box"
      class="relative rounded-md outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
      :style="{ height: `${height}px` }"
      tabindex="0"
      role="group"
      aria-label="每天的流量，聚焦后用左右方向键逐天查看"
      @keydown="onKey"
      @focus="onFocus"
      @blur="active = null"
      @pointerleave="onLeave"
    >
      <svg v-if="width" :width="width" :height="height" class="absolute inset-0 block" aria-hidden="true">
        <g class="text-[11px] tabular-nums">
          <template v-for="t in scale.ticks" :key="t.bytes">
            <line :x1="pad.left" :x2="width - pad.right" :y1="y(t.bytes) + 0.5" :y2="y(t.bytes) + 0.5" class="stroke-border" />
            <text :x="pad.left - 8" :y="y(t.bytes)" text-anchor="end" dominant-baseline="middle" class="fill-muted-foreground">{{ t.text }}</text>
          </template>
        </g>
        <rect v-if="active != null" :x="pad.left + slot * active" :y="pad.top" :width="slot" :height="plotH" rx="4" class="fill-muted" />
        <g v-for="(segs, i) in bars" :key="i">
          <path v-for="(s, k) in segs" :key="k" :d="s.d" :class="s.fill" />
        </g>
        <text
          v-for="l in xLabels"
          :key="l.x"
          :x="l.x"
          :y="height - 6"
          :text-anchor="l.anchor"
          class="fill-muted-foreground text-[11px] tabular-nums"
        >
          {{ l.text }}
        </text>
        <rect
          v-for="(_, i) in days"
          :key="`hit-${i}`"
          :x="pad.left + slot * i"
          :y="pad.top"
          :width="slot"
          :height="plotH"
          fill="transparent"
          @pointerenter="active = i"
        />
      </svg>

      <p v-if="!peak" class="pointer-events-none absolute inset-x-0 top-1/2 -translate-y-1/2 text-center text-sm text-muted-foreground">
        这段时间没有流量
      </p>

      <div
        v-if="current"
        class="pointer-events-none absolute z-10 min-w-36 rounded-lg border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-md"
        :style="tipStyle"
        aria-hidden="true"
      >
        <div class="mb-1.5 text-muted-foreground">{{ dayLabel(active!) }}</div>
        <div class="space-y-1 tabular-nums">
          <div v-for="s in [...series].reverse()" :key="s.label" class="flex items-center gap-2">
            <span :class="['size-2 rounded-[2px]', s.dot]" />
            <span class="font-semibold">{{ fmtTraffic(s.value(current)) }}</span>
            <span class="text-muted-foreground">{{ s.label }}</span>
          </div>
          <div class="flex items-center gap-2 border-t pt-1">
            <span class="w-2" />
            <span class="font-semibold">{{ fmtTraffic(current.up + current.down) }}</span>
            <span class="text-muted-foreground">合计</span>
          </div>
        </div>
      </div>
    </div>

    <p class="sr-only" aria-live="polite">{{ liveText }}</p>
    <div class="sr-only">
      <table>
        <caption>每天的流量</caption>
        <thead>
          <tr>
            <th>日期</th>
            <th>下行</th>
            <th>上行</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(d, i) in days" :key="d.start">
            <td>{{ dayLabel(i) }}</td>
            <td>{{ fmtTraffic(d.down) }}</td>
            <td>{{ fmtTraffic(d.up) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
