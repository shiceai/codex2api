<script setup lang="ts">
import { computed, nextTick, ref, useId, watch, type Component } from 'vue'
import { useElementSize, useResizeObserver } from '@vueuse/core'
import { TrendingDown, TrendingUp } from '@lucide/vue'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent } from '@/components/ui/card'

// 指标卡（概览、用量页的统计）：浅色色块里的图标和名称、主数字和较昨日的涨跌胶囊，右上是最近 12 个整小时的小趋势线（只看走向，
// 不带坐标；账号卡换成可用比例的小环形图），底部两格次级信息（见模板里的说明）。
// 涨跌用描边胶囊（正文色、加粗）、趋势图标和带正负号的百分比，不着红绿：请求、Token、费用变多变少本身没有好坏，
// 红绿在国内还有"红涨绿跌"的相反读法。手机上卡片窄，小趋势线不显示。
export interface MetricDetail {
  label: string
  value: string
  tone?: 'good' | 'bad' // 可用为绿、不可用（大于 0 时）为红；其余用正文色
  // parts 是分段上色的数值（如成功数绿、失败数红），段间用灰色的"/"隔开，有时代替 value 显示；value 仍要给出整格文字。
  parts?: { text: string; tone?: 'good' | 'bad' }[]
  title?: string // 悬停说明
}
export interface MetricDelta {
  pct: number // 较昨日同一时段的变化，0.12 表示多了 12%
  title: string
}
// 卡片的颜色：图标色块和小趋势线同色，取校验过的分类色（浅色、深色各有一组）。
export type MetricTone = 'blue' | 'green' | 'amber' | 'orange'
const props = defineProps<{
  title: string
  icon: Component
  tone: MetricTone
  value: string
  valueTitle?: string // 主数字的悬停说明（如费用是估算）
  delta?: MetricDelta | null
  details: [MetricDetail, MetricDetail]
  spark?: number[] // 最近几个小时的值，按时间升序
  ring?: { part: number; total: number } // 小环形图：part 占 total 的比例
  // 同一排的卡片有一张放不下时由外面统一设上（见 cramped）：stacked 把底部两格改成上下排，deltaBelow 把涨跌胶囊
  // 放到主数字下面一行。
  stacked?: boolean
  deltaBelow?: boolean
}>()
// MetricCramped 是这张卡哪里放不下：底部两格左右排（details）、主数字和涨跌胶囊同一行（delta）。
export interface MetricCramped {
  details: boolean
  delta: boolean
}
// cramped 报告这张卡哪里放不下，外面汇总后设 stacked、deltaBelow，同一排的卡片一起改排法。
const emit = defineEmits<{ cramped: [value: MetricCramped] }>()

// 类名写全，Tailwind 才扫描得到；color 是渐变用的颜色变量（SVG 的 stop-color 没有对应的工具类）。
const tones: Record<MetricTone, { chip: string; line: string; dot: string; color: string }> = {
  blue: { chip: 'bg-cat-1/12 text-cat-1', line: 'stroke-cat-1', dot: 'fill-cat-1', color: 'var(--cat-1)' },
  green: { chip: 'bg-cat-3/12 text-cat-3', line: 'stroke-cat-3', dot: 'fill-cat-3', color: 'var(--cat-3)' },
  amber: { chip: 'bg-cat-4/15 text-cat-4', line: 'stroke-cat-4', dot: 'fill-cat-4', color: 'var(--cat-4)' },
  orange: { chip: 'bg-cat-2/12 text-cat-2', line: 'stroke-cat-2', dot: 'fill-cat-2', color: 'var(--cat-2)' },
}
const detailTones = { good: 'text-emerald-700 dark:text-emerald-400', bad: 'text-destructive' }

// fmtPct 带正负号（负号用 U+2212，和加号等宽）。
function fmtPct(p: number): string {
  const v = Math.abs(p) * 100
  return (p > 0 ? '+' : '−') + (v >= 100 ? `${Math.round(v)}%` : `${v.toFixed(v >= 10 ? 0 : 1)}%`)
}

// 小趋势线：按实际像素画（不拉伸），按最大值缩放（全为 0 时贴底），上下留边；单调三次曲线连点，平滑又不会冲出
// 真实的数值范围；线下面是从线往下渐隐的面积，最后一个点画小圆点。
const sparkBox = ref<HTMLElement | null>(null)
const { width: sparkW, height: sparkH } = useElementSize(sparkBox)
const gradId = useId()
const sparkPts = computed(() => {
  const vs = props.spark ?? []
  if (vs.length < 2 || !sparkW.value || !sparkH.value) return null
  const max = Math.max(...vs)
  const pad = 4 // 上下留边，放得下末尾的圆点
  const w = sparkW.value - pad
  const h = sparkH.value - pad * 2
  return vs.map((v, i): [number, number] => [(i / (vs.length - 1)) * w, pad + h - (max ? (v / max) * h : 0)])
})
const sparkLine = computed(() => (sparkPts.value ? monotonePath(sparkPts.value) : ''))
const sparkArea = computed(() => {
  const pts = sparkPts.value
  if (!pts) return ''
  const last = pts[pts.length - 1]!
  return `${sparkLine.value}L${last[0]},${sparkH.value}L${pts[0]![0]},${sparkH.value}Z`
})

// monotonePath 用单调三次插值（Fritsch–Carlson，同 d3 的 curveMonotoneX）连接横坐标递增的点：曲线在相邻两点之间
// 不会超出它们的取值，不出现假的波峰波谷。
function monotonePath(pts: [number, number][]): string {
  const n = pts.length
  const slope: number[] = []
  for (let i = 0; i < n - 1; i++) slope.push((pts[i + 1]![1] - pts[i]![1]) / (pts[i + 1]![0] - pts[i]![0]))
  const t = pts.map((_, i) => (i === 0 ? slope[0]! : i === n - 1 ? slope[n - 2]! : slope[i - 1]! * slope[i]! <= 0 ? 0 : (slope[i - 1]! + slope[i]!) / 2))
  for (let i = 0; i < n - 1; i++) {
    if (slope[i] === 0) {
      t[i] = 0
      t[i + 1] = 0
      continue
    }
    const a = t[i]! / slope[i]!
    const b = t[i + 1]! / slope[i]!
    const s = a * a + b * b
    if (s > 9) {
      const k = 3 / Math.sqrt(s)
      t[i] = k * a * slope[i]!
      t[i + 1] = k * b * slope[i]!
    }
  }
  const f = (v: number) => v.toFixed(2)
  let d = `M${f(pts[0]![0])},${f(pts[0]![1])}`
  for (let i = 0; i < n - 1; i++) {
    const [x0, y0] = pts[i]!
    const [x1, y1] = pts[i + 1]!
    const h = (x1 - x0) / 3
    d += `C${f(x0 + h)},${f(y0 + t[i]! * h)} ${f(x1 - h)},${f(y1 - t[i + 1]! * h)} ${f(x1)},${f(y1)}`
  }
  return d
}

// 底部两格放不放得下：量每格标签和数值文字的实际宽度（Range 量的是文字本身，不受当前排法影响，改排法后不会来回跳），
// 加上间距超过格子的内宽就算放不下；有一格放不下，两格一起改成上下排，同一张卡里高矮一致，并报给外面（见 cramped）。
const detailBox = ref<HTMLElement | null>(null)
const detailsCramped = ref(false)
const stackDetails = computed(() => props.stacked || detailsCramped.value)
const GAP = 8
function textWidth(el: Element | null): number {
  if (!el) return 0
  const r = document.createRange()
  r.selectNodeContents(el)
  return r.getBoundingClientRect().width
}
function fitDetails() {
  const cells = detailBox.value ? [...detailBox.value.children] : []
  detailsCramped.value = cells.some((cell) => {
    const st = getComputedStyle(cell)
    const inner = cell.clientWidth - parseFloat(st.paddingLeft) - parseFloat(st.paddingRight)
    return textWidth(cell.querySelector('dt')) + GAP + textWidth(cell.querySelector('dd')) > inner
  })
}
useResizeObserver(detailBox, fitDetails)
watch(() => props.details.map((d) => d.label + d.value).join('|'), () => nextTick(fitDetails))

// 主数字和涨跌胶囊同一行放不放得下：左栏能用的宽度是顶部这一行减去右上的小趋势线或环形图（隐藏时为 0）和间距，
// 不够放数字、间距和胶囊就算放不下，胶囊改到数字下面一行。两边的宽度都不随胶囊放哪一行变，不会来回跳。
const topRow = ref<HTMLElement | null>(null)
const valueEl = ref<HTMLElement | null>(null)
const deltaCramped = ref(false)
const deltaBelowValue = computed(() => props.deltaBelow || deltaCramped.value)
function fitDelta() {
  const row = topRow.value
  const badge = row?.querySelector('[data-slot=badge]')
  if (!row || !badge || !valueEl.value) {
    deltaCramped.value = false
    return
  }
  const side = row.children[1]?.getBoundingClientRect().width ?? 0
  const room = row.clientWidth - (side ? side + 12 : 0) // 12 是这一行的 gap-3
  deltaCramped.value = valueEl.value.getBoundingClientRect().width + GAP + badge.getBoundingClientRect().width > room
}
useResizeObserver(topRow, fitDelta)
watch(() => [props.value, props.delta?.pct], () => nextTick(fitDelta))

watch([detailsCramped, deltaCramped], ([details, delta]) => emit('cramped', { details, delta }))

// 小环形图：半径 20、线宽 6，part 段从 12 点钟方向顺时针画，其余是失败色（没有时是底色）。
const R = 20
const C = 2 * Math.PI * R
const ringFrac = computed(() => (props.ring && props.ring.total ? props.ring.part / props.ring.total : 0))
</script>

<template>
  <!-- 底部两格贴着卡片底边（mt-auto）：同一排的卡片一样高，上面的内容高矮不一（如账号卡没有涨跌胶囊）时底部也对齐 -->
  <Card size="sm" class="min-w-0">
    <CardContent class="flex flex-1 flex-col gap-3">
      <div ref="topRow" class="flex items-start justify-between gap-3">
        <div class="min-w-0 space-y-2.5">
          <div class="flex items-center gap-2">
            <span :class="['flex size-7 shrink-0 items-center justify-center rounded-lg', tones[tone].chip]" aria-hidden="true">
              <component :is="icon" class="size-4" />
            </span>
            <span class="truncate text-sm text-muted-foreground">{{ title }}</span>
          </div>
          <!-- 主数字和涨跌胶囊：放得下时同一行；这张或同一排别的卡放不下时胶囊在数字下面一行（deltaBelowValue，见 fitDelta） -->
          <div :class="deltaBelowValue ? 'flex flex-col items-start gap-1.5' : 'flex flex-wrap items-center gap-x-2 gap-y-1'">
            <!-- 大号数字用比例数字，tabular-nums 只用于需要竖向对齐的地方 -->
            <span ref="valueEl" class="text-[1.75rem] leading-none font-semibold tracking-tight" :title="valueTitle">{{ value }}</span>
            <Badge
              v-if="delta && delta.pct !== 0"
              as="span"
              variant="outline"
              class="font-semibold tabular-nums [&>svg]:size-3.5!"
              :title="delta.title"
            >
              <component :is="delta.pct > 0 ? TrendingUp : TrendingDown" aria-hidden="true" />
              <span class="sr-only">{{ delta.pct > 0 ? '较昨日多' : '较昨日少' }}</span>{{ fmtPct(delta.pct) }}
            </Badge>
          </div>
        </div>
        <!-- 右上：小趋势线（渐隐面积加 1.5px 线，末尾小圆点），或小环形图 -->
        <div
          v-if="spark && spark.length >= 2"
          ref="sparkBox"
          class="mt-1 hidden h-12 w-24 shrink-0 @xl/main:block @5xl/main:w-20 @7xl/main:w-28"
          aria-hidden="true"
        >
          <svg v-if="sparkPts" :width="sparkW" :height="sparkH" class="block overflow-visible">
            <defs>
              <linearGradient :id="gradId" x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" :stop-color="tones[tone].color" stop-opacity="0.22" />
                <stop offset="100%" :stop-color="tones[tone].color" stop-opacity="0" />
              </linearGradient>
            </defs>
            <path :d="sparkArea" :fill="`url(#${gradId})`" />
            <path :d="sparkLine" fill="none" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" :class="tones[tone].line" />
            <circle :cx="sparkPts[sparkPts.length - 1]![0]" :cy="sparkPts[sparkPts.length - 1]![1]" r="2.5" :class="tones[tone].dot" />
          </svg>
        </div>
        <svg v-else-if="ring" viewBox="0 0 52 52" class="mt-0.5 size-13 shrink-0" aria-hidden="true">
          <circle cx="26" cy="26" :r="R" fill="none" stroke-width="6" :class="ring.total > ring.part ? 'stroke-chart-failure' : 'stroke-muted'" />
          <circle
            v-if="ringFrac > 0"
            cx="26"
            cy="26"
            :r="R"
            fill="none"
            stroke-width="6"
            class="stroke-status-good"
            :stroke-dasharray="`${ringFrac * C} ${C}`"
            transform="rotate(-90 26 26)"
          />
          <text x="26" y="26" text-anchor="middle" dominant-baseline="central" class="fill-foreground text-[11px] font-semibold tabular-nums">
            {{ Math.round(ringFrac * 100) }}%
          </text>
        </svg>
      </div>
      <!-- 底部两格：够宽时左右两格、中间竖线，每格标签在左数值在右；这张或同一排别的卡有一格放不下时，两格一起改成
           标签在上、数值在下（stackDetails，见 fitDetails）；卡片窄（手机上两列）时上下两行，每行标签在左数值在右，
           不然数值放不下被截断 -->
      <dl
        ref="detailBox"
        class="mt-auto grid grid-cols-1 divide-y rounded-lg bg-muted/60 text-xs @xl/main:grid-cols-2 @xl/main:divide-x @xl/main:divide-y-0"
      >
        <div
          v-for="d in details"
          :key="d.label"
          :class="['min-w-0 px-2.5 py-1.5', stackDetails ? 'space-y-0.5' : 'flex items-baseline justify-between gap-2']"
          :title="d.title"
        >
          <dt class="shrink-0 truncate text-muted-foreground">{{ d.label }}</dt>
          <dd :class="['min-w-0 truncate font-semibold tabular-nums @xl/main:text-sm', d.tone && detailTones[d.tone]]">
            <template v-if="d.parts">
              <template v-for="(p, i) in d.parts" :key="i">
                <span v-if="i" class="font-normal text-muted-foreground"> / </span>
                <span :class="p.tone && detailTones[p.tone]">{{ p.text }}</span>
              </template>
            </template>
            <template v-else>{{ d.value }}</template>
          </dd>
        </div>
      </dl>
    </CardContent>
  </Card>
</template>
