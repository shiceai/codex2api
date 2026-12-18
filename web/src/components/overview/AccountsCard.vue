<script setup lang="ts">
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import type { AccountUsage, PoolStatus } from '@/api/client'
import { agoParts, fmtDuration, fmtNum, fmtTokens } from '@/lib/utils'
import { fmtRateValue, fmtTokRate } from '@/lib/usage'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import InfoPopover from '@/components/InfoPopover.vue'

// 概览的"账号"卡，三块：
//   - 并发：进行中 / 能接请求的账号的并发上限之和，加默认并发、上限合计、空闲三个小格；
//   - 今日账号用量：一行一个账号（首字母头像、名称、套餐、邮箱，右边请求、Token、平均首字、平均速率、最近使用），
//     按请求数，最多 6 个；
//   - 号池状态：可用数（含有模型在冷却的，和指标卡一致）、分布条和四个状态的列表（正常、冷却中、暂停、待处理）。
// 右边五列按内容的比例分宽（各行对齐，手机上跟着缩），速率只写数字、悬停看单位，省出名称的宽度。
// 够宽时三块并排；中等宽度时并发和号池状态并排、账号用量占一整行；手机上从上到下排。
// 进行中的请求数用实时轮询（/live）的值，没取到时用概览接口的快照。
const props = defineProps<{ pool: PoolStatus; accounts: AccountUsage[]; liveInFlight: Record<string, number> | null; liveTotal: number | null }>()

const LIMIT = 6

const inFlight = computed(() => props.liveTotal ?? props.pool.in_flight)
const slotPct = computed(() => (props.pool.slots ? Math.min(100, (inFlight.value / props.pool.slots) * 100) : 0))

// 号池状态：四组互斥，颜色和分布条一致，每组都有名称和数字（不只靠颜色）。note 是会变的补充（预热中几个、
// 待处理里各类几个），没有时为空；每组是什么写在标题旁的 ⓘ 里。
interface State {
  key: string
  label: string
  count: number
  note: string
  color: string // 分布条和行首小方块的颜色
}
const states = computed<State[]>(() => {
  const p = props.pool
  const manual = p.disabled - p.banned - p.token_invalid
  const pending = [
    p.banned ? `被封 ${p.banned}` : '',
    p.token_invalid ? `凭据失效 ${p.token_invalid}` : '',
    manual > 0 ? `手动停用 ${manual}` : '',
  ].filter(Boolean)
  return [
    { key: 'ok', label: '正常', count: p.available + p.warming, note: p.warming ? `含预热中 ${p.warming}` : '', color: 'bg-status-good' },
    { key: 'cooling', label: '冷却中', count: p.cooling, note: '', color: 'bg-chart-warning' },
    { key: 'paused', label: '暂停', count: p.paused, note: '', color: 'bg-muted-foreground/50' },
    { key: 'pending', label: '待处理', count: p.disabled, note: pending.join(' · '), color: 'bg-chart-failure' },
  ]
})
// 可用 = 正常 + 冷却中（冷却按模型算，账号仍能接别的模型），和指标卡的"可用"一致。
const usable = computed(() => props.pool.available + props.pool.warming + props.pool.cooling)

const rows = computed(() =>
  props.accounts.slice(0, LIMIT).map((a) => ({
    ...a,
    live: props.liveInFlight ? (props.liveInFlight[String(a.account_id)] ?? 0) : a.in_flight,
  })),
)
const more = computed(() => Math.max(0, props.accounts.length - LIMIT))
const nameOf = (a: AccountUsage) => a.name || `已删除 #${a.account_id}`
const initialOf = (a: AccountUsage) => (a.name || '#').trim().charAt(0).toUpperCase()
</script>

<template>
  <Card>
    <CardHeader>
      <CardTitle>账号</CardTitle>
      <CardAction>
        <Button variant="outline" size="sm" as-child><RouterLink to="/accounts">管理账号</RouterLink></Button>
      </CardAction>
    </CardHeader>
    <CardContent
      class="grid gap-6 @3xl/main:grid-cols-2 @6xl/main:grid-cols-[minmax(0,0.85fr)_minmax(0,1.35fr)_minmax(0,0.95fr)] @6xl/main:gap-8"
    >
      <!-- 并发 -->
      <section class="min-w-0 space-y-2.5" aria-label="并发">
        <h3 class="text-sm font-semibold">并发</h3>
        <div class="rounded-xl bg-muted/50 p-4">
          <div class="text-xs text-muted-foreground" title="进行中的请求 / 能接请求的账号的并发上限之和">进行中 / 上限合计</div>
          <div class="mt-1 flex items-baseline gap-1.5 tabular-nums">
            <span class="text-3xl leading-tight font-semibold">{{ fmtNum(inFlight) }}</span>
            <span class="text-lg text-muted-foreground">/ {{ fmtNum(pool.slots) }}</span>
          </div>
          <div class="mt-3 h-2 overflow-hidden rounded-full bg-background" aria-hidden="true">
            <div class="h-full rounded-full bg-cat-1 transition-[width]" :style="{ width: `${slotPct}%` }" />
          </div>
        </div>
        <dl class="grid grid-cols-3 gap-2.5">
          <div class="rounded-xl bg-muted/50 px-3 py-2.5" title="能接请求的账号里单个账号的并发上限（按套餐的默认值或单独设置的）">
            <dt class="text-xs text-muted-foreground">单号上限</dt>
            <dd class="mt-0.5 text-lg font-semibold tabular-nums">
              <template v-if="!pool.limit_max">—</template>
              <template v-else-if="pool.limit_min === pool.limit_max">{{ pool.limit_max }}</template>
              <template v-else>{{ pool.limit_min }}<span class="text-muted-foreground">～</span>{{ pool.limit_max }}</template>
            </dd>
          </div>
          <div class="rounded-xl bg-muted/50 px-3 py-2.5" title="能接请求的账号的并发上限之和（预热中的按压低后的算）">
            <dt class="text-xs text-muted-foreground">上限合计</dt>
            <dd class="mt-0.5 text-lg font-semibold tabular-nums">{{ fmtNum(pool.slots) }}</dd>
          </div>
          <div class="rounded-xl bg-muted/50 px-3 py-2.5">
            <dt class="text-xs text-muted-foreground">空闲</dt>
            <dd class="mt-0.5 text-lg font-semibold tabular-nums">{{ fmtNum(Math.max(0, pool.slots - inFlight)) }}</dd>
          </div>
        </dl>
      </section>

      <!-- 今日账号用量：中等宽度时占一整行（排在最后） -->
      <section
        class="min-w-0 space-y-2.5 @3xl/main:order-last @3xl/main:col-span-2 @6xl/main:order-none @6xl/main:col-span-1"
        aria-label="今日账号用量"
      >
        <div class="flex items-baseline justify-between gap-2">
          <h3 class="text-sm font-semibold">今日账号用量</h3>
          <span class="text-xs text-muted-foreground">按请求数</span>
        </div>
        <ul v-if="rows.length" class="space-y-2">
          <li
            v-for="a in rows"
            :key="a.account_id"
            class="grid grid-cols-[auto_minmax(0,1fr)] items-center gap-x-3 gap-y-2 rounded-xl bg-muted/50 px-3 py-2.5 @xl/main:grid-cols-[auto_minmax(0,1fr)_auto]"
          >
            <span
              class="flex size-9 shrink-0 items-center justify-center rounded-full bg-background text-sm font-semibold ring-1 ring-border"
              aria-hidden="true"
            >
              {{ initialOf(a) }}
            </span>
            <div class="min-w-0">
              <div class="flex min-w-0 items-baseline gap-1.5">
                <span :class="['truncate text-sm font-semibold', !a.name && 'text-muted-foreground']" :title="nameOf(a)">{{ nameOf(a) }}</span>
                <Badge v-if="a.plan" variant="secondary" class="shrink-0 px-1.5 text-[11px]">{{ a.plan }}</Badge>
                <span v-if="a.live" class="shrink-0 text-xs text-muted-foreground tabular-nums">进行中 {{ a.live }}</span>
                <span v-if="a.errors" class="shrink-0 text-xs text-destructive tabular-nums">失败 {{ fmtNum(a.errors) }}</span>
              </div>
              <div v-if="a.email && a.email !== a.name" class="truncate text-xs text-muted-foreground" :title="a.email">{{ a.email }}</div>
            </div>
            <dl
              class="col-span-2 grid grid-cols-[2.5fr_3fr_3.25fr_2.75fr_4.5fr] gap-x-3 text-right @xl/main:col-span-1 @xl/main:w-[19rem]"
            >
              <div>
                <dt class="text-[11px] text-muted-foreground">请求</dt>
                <dd class="text-sm font-semibold tabular-nums">{{ fmtNum(a.requests) }}</dd>
              </div>
              <div>
                <dt class="text-[11px] text-muted-foreground">Token</dt>
                <dd class="text-sm font-semibold tabular-nums">{{ fmtTokens(a.total_tokens) }}</dd>
              </div>
              <div title="今日成功请求的平均首字">
                <dt class="text-[11px] text-muted-foreground">首字</dt>
                <dd class="text-sm font-semibold whitespace-nowrap tabular-nums">{{ a.first_token_avg == null ? '—' : fmtDuration(a.first_token_avg) }}</dd>
              </div>
              <div :title="`今日的平均速率${a.rate_avg == null ? '' : `：${fmtTokRate(a.rate_avg)}`}（上游开始响应后每秒输出的 Token，含推理）`">
                <dt class="text-[11px] text-muted-foreground">速率</dt>
                <dd class="text-sm font-semibold whitespace-nowrap tabular-nums">{{ a.rate_avg == null ? '—' : fmtRateValue(a.rate_avg) }}</dd>
              </div>
              <!-- 中文在同字号下比数字显大，只加粗数字，单位按标签的样式写；"刚刚"没有数字，常规字重 -->
              <div>
                <dt class="text-[11px] text-muted-foreground">最近</dt>
                <dd v-if="agoParts(a.last_at).n == null" class="text-[13px] whitespace-nowrap">{{ agoParts(a.last_at).unit }}</dd>
                <dd v-else class="whitespace-nowrap">
                  <span class="text-sm font-semibold tabular-nums">{{ agoParts(a.last_at).n }}</span><span class="ml-0.5 text-[11px] text-muted-foreground">{{ agoParts(a.last_at).unit }}</span>
                </dd>
              </div>
            </dl>
          </li>
        </ul>
        <p v-else class="rounded-xl bg-muted/50 px-4 py-8 text-center text-sm text-muted-foreground">今天还没有请求</p>
        <p v-if="more" class="text-xs text-muted-foreground">另有 {{ more }} 个账号今天有请求</p>
      </section>

      <!-- 号池状态 -->
      <section class="min-w-0 space-y-2.5" aria-label="号池状态">
        <div class="flex items-center justify-between gap-2">
          <h3 class="flex items-center gap-1 text-sm font-semibold">
            号池状态
            <InfoPopover label="号池状态">
              <p>正常：能接请求，没有模型在冷却（含新号预热中的）。</p>
              <p>冷却中：有模型在冷却，其它模型照常可用，所以也算可用。</p>
              <p>暂停：账号绑定的代理连不上或已停用，或开了只用绑定代理的账号时没绑代理。</p>
              <p>待处理：停用的（被封、凭据失效、手动停用），要去账号页处理。</p>
            </InfoPopover>
          </h3>
          <span class="text-sm tabular-nums" title="能接请求的账号，含有模型在冷却的">
            <span class="text-muted-foreground">可用</span>
            <span class="ml-1 text-xl font-semibold">{{ usable }}</span><span class="text-muted-foreground"> / {{ pool.total }}</span>
          </span>
        </div>
        <!-- 分布条：各段按账号数占宽，段间 2px 缝 -->
        <div v-if="pool.total" class="flex h-2.5 gap-0.5 overflow-hidden rounded-full" aria-hidden="true">
          <div
            v-for="s in states.filter((x) => x.count > 0)"
            :key="s.key"
            :class="['h-full first:rounded-l-full last:rounded-r-full', s.color]"
            :style="{ flexGrow: s.count, flexBasis: 0 }"
          />
        </div>
        <div v-else class="h-2.5 rounded-full bg-muted" aria-hidden="true" />
        <!-- 四个状态：一行一个，数量为 0 的也列出（灰色），表示这一类没有；点一行到账号页看这一类（带 ?state= 筛选） -->
        <ul class="divide-y overflow-hidden rounded-xl bg-muted/50 text-sm">
          <li v-for="s in states" :key="s.key">
            <RouterLink
              :to="{ path: '/accounts', query: { state: s.key } }"
              :title="`在账号页查看${s.label}的账号`"
              class="flex min-w-0 items-center gap-2.5 px-3 py-2 outline-none hover:bg-muted focus-visible:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:ring-inset"
            >
              <span :class="['size-2.5 shrink-0 rounded-[3px]', s.color]" aria-hidden="true" />
              <span class="shrink-0">{{ s.label }}</span>
              <span v-if="s.note" class="min-w-0 truncate text-xs text-muted-foreground">{{ s.note }}</span>
              <span :class="['ml-auto shrink-0 font-semibold tabular-nums', !s.count && 'text-muted-foreground']">{{ s.count }}</span>
            </RouterLink>
          </li>
        </ul>
      </section>
    </CardContent>
  </Card>
</template>
