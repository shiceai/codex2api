<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Pencil, RefreshCw, RotateCcw } from '@lucide/vue'
import { toast } from 'vue-sonner'
import { api, errorMessage, type MeteringView, type Price, type PriceRow, type PriceSourceStatus, type PricesView } from '@/api/client'
import { cacheRates, fmtRate } from '@/lib/cost'
import { setMetering } from '@/lib/metering'
import { officialModelId } from '@/lib/models'
import { toastError } from '@/lib/toast'
import { fmtAgo, fmtNum } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import SettingCard from './SettingCard.vue'
import SettingGrid from './SettingGrid.vue'
import SettingRow from './SettingRow.vue'
import UnitInput from './UnitInput.vue'
import UnsavedBar from './UnsavedBar.vue'
import { Table, TableBody, TableCell, TableEmpty, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import DotBadge from '@/components/DotBadge.vue'
import IconAction from '@/components/IconAction.vue'
import LoadError from '@/components/LoadError.vue'
import PriceDialog from './PriceDialog.vue'

// 价格：上面是官方价格页的同步状态（可立即同步）、用量口径（扣除 Kiro 系统提示、模拟提示缓存）和成本折算（Credit 单价、
// 下游倍率、按 credit 对齐），后两张卡片是同一个设置，共用保存栏；下面是号池里各模型家族的价格，有价格的列成表格，
// 没有价格的排成标签，都可手动设价，手动价可恢复官方价。价格只用来估算用量的费用，不扣费。
const router = useRouter()
const view = ref<PricesView | null>(null)
const loadError = ref('')
const syncing = ref(false)
const busy = ref('')
const editing = ref<PriceRow | null>(null)
const dialogOpen = ref(false)

const vendorLabels: Record<string, string> = { anthropic: 'Anthropic' }
const vendorLabel = (v: string) => vendorLabels[v] ?? v


async function load() {
  try {
    const [prices, metering] = await Promise.all([
      api.get<PricesView>('/api/admin/prices'),
      api.get<MeteringView>('/api/admin/settings/metering'),
    ])
    view.value = prices
    applyMetering(metering)
    loadError.value = ''
  } catch (e) {
    loadError.value = errorMessage(e)
  }
}
onMounted(load)

// 用量口径：表单里倍率为 NaN 表示没设（输入框留空），存成 0。
interface MeteringForm {
  deduct: boolean
  cache: boolean
  rate: number
  creditPrice: number
  align: boolean
  alignRate: number
}
const metering = ref<MeteringView | null>(null)
const form = ref<MeteringForm | null>(null)
const saved = ref('')
const saving = ref(false)
const dirty = computed(() => !!form.value && JSON.stringify(form.value) !== saved.value)
// 按 credit 对齐要先有 credit 单价；对齐倍率在开关下面填（目标是 credit 单价 ÷ 对齐倍率，和下游倍率无关）。
const canAlign = computed(() => !!form.value && form.value.creditPrice > 0)
const problem = computed(() => {
  const f = form.value
  if (!f) return ''
  if (!Number.isNaN(f.rate) && !(f.rate >= 0 && f.rate <= 100)) return '下游倍率应在 0～100，留空表示不设'
  if (!Number.isNaN(f.creditPrice) && !(f.creditPrice >= 0 && f.creditPrice <= 100)) return 'Credit 单价应在 0～100 美元，留空表示不折合'
  if (!Number.isNaN(f.alignRate) && !(f.alignRate >= 0 && f.alignRate <= 100)) return '对齐倍率应在 0～100'
  if (f.align && !canAlign.value) return '按 credit 对齐要先设 Credit 单价'
  if (f.align && !(f.alignRate > 0)) return '按 credit 对齐要填对齐倍率'
  return ''
})
function applyMetering(v: MeteringView) {
  metering.value = v
  const r = v.settings.downstream_rate
  const price = v.settings.credit_price
  form.value = {
    deduct: v.settings.deduct_system_prompt,
    cache: v.settings.simulate_cache,
    rate: r > 0 ? r : NaN,
    creditPrice: price > 0 ? price : NaN,
    align: v.settings.align_to_credit,
    alignRate: v.settings.align_rate > 0 ? v.settings.align_rate : NaN,
  }
  saved.value = JSON.stringify(form.value)
  setMetering(v.settings)
}
async function saveMetering() {
  const f = form.value
  if (!f || problem.value) return
  saving.value = true
  try {
    applyMetering(
      await api.put<MeteringView>('/api/admin/settings/metering', {
        deduct_system_prompt: f.deduct,
        simulate_cache: f.cache,
        downstream_rate: Number.isNaN(f.rate) ? 0 : f.rate,
        credit_price: Number.isNaN(f.creditPrice) ? 0 : f.creditPrice,
        align_to_credit: f.align,
        align_rate: Number.isNaN(f.alignRate) ? 0 : f.alignRate,
      }),
    )
  } catch (e) {
    toastError('保存用量口径失败', e)
  } finally {
    saving.value = false
  }
}
function discardMetering() {
  form.value = JSON.parse(saved.value, (_, v) => (v === null ? NaN : v))
}

const sources = computed<PriceSourceStatus[]>(() => view.value?.status.sources ?? [])

async function sync() {
  syncing.value = true
  try {
    view.value = await api.post<PricesView>('/api/admin/prices/sync')
    const failed = sources.value.filter((s) => !s.ok)
    if (!failed.length) {
      toast.success('已同步官方价格', { description: sources.value.map((s) => `${vendorLabel(s.vendor)} ${s.prices} 个`).join('，') })
    } else {
      toast.warning(`${failed.length} 个价格页同步失败，保留原价格`, {
        description: failed.map((s) => `${vendorLabel(s.vendor)}：${s.error}`).join('\n'),
        duration: 10000,
        classes: { description: 'whitespace-pre-line' },
      })
    }
  } catch (e) {
    toastError('同步官方价格失败', e)
  } finally {
    syncing.value = false
  }
}

function edit(row: PriceRow) {
  editing.value = row
  dialogOpen.value = true
}
// 删除手动价：有官方价时恢复官方价，没有时这个模型之后不再计费。
async function revert(row: PriceRow) {
  busy.value = row.model
  try {
    view.value = await api.del<PricesView>(`/api/admin/prices/${encodeURIComponent(row.model)}`)
  } catch (e) {
    toastError(`${row.official ? '恢复官方价' : '删除手动价'}失败：${row.model}`, e)
  } finally {
    busy.value = ''
  }
}

// 有价格的列进表格，没有价格的排成标签（点一下设价），各自按名字排。
const allRows = computed(() => [...(view.value?.models ?? [])].sort((a, b) => a.model.localeCompare(b.model)))
const rows = computed(() => allRows.value.filter((r) => r.price))
const unpriced = computed(() => allRows.value.filter((r) => !r.price))

const tierOrder = ['low', 'medium', 'high', 'xhigh']
// 号池里属于这个家族的档位，如 low、medium、high；没有档位的模型不显示。
function tiersOf(row: PriceRow): string {
  if (!row.ids.length) return '号池里没有这个模型'
  const tiers = row.ids.filter((id) => id !== row.model).map((id) => id.slice(row.model.length + 1))
  if (!tiers.length) return ''
  return tiers.sort((a, b) => (tierOrder.indexOf(a) + 1 || 99) - (tierOrder.indexOf(b) + 1 || 99)).join('、')
}

const now = Date.now()
// 当前生效的单价：限时价还没到期时用限时价。
function current(p: Price) {
  return p.promo && p.promo.end > now ? p.promo : p
}
const kTokens = (n: number) => `${Math.round(n / 1000)}K`
const md = (ms: number) => `${new Date(ms).getMonth() + 1} 月 ${new Date(ms).getDate()} 日`
// 价格下面的补充说明：用的是别的型号的官方价（别名；只是同一模型的官方写法时不提）、限时价什么时候恢复原价、长提示的分档价。
function note(row: PriceRow): string {
  const e = row.price
  if (!e) return ''
  const p = e.price
  const parts: string[] = []
  if (e.model !== row.model && e.model !== officialModelId(row.model)) parts.push(`按 ${e.model} 的官方价`)
  if (p.promo && p.promo.end > now) parts.push(`限时价，${md(p.promo.end)}起输入 ${fmtRate(p.input)}、输出 ${fmtRate(p.output)}`)
  else if (p.tier) parts.push(`提示超过 ${kTokens(p.tier.threshold)} 时输入 ${fmtRate(p.tier.input)}、输出 ${fmtRate(p.tier.output)}`)
  return parts.join('；')
}
function sourceText(row: PriceRow): string {
  return row.price?.source === 'manual' ? '手动' : '官方'
}
// 价格表空着时的说明：号池里没有模型，或模型都还没有价格（都在下面的标签里）。
const emptyText = computed(() => (allRows.value.length ? '还没有模型有价格' : '号池里还没有模型'))
</script>

<template>
  <div class="space-y-6">
    <LoadError v-if="loadError" :message="loadError" />

    <SettingGrid>
      <SettingCard title="官方价格" description="按官方 API 价格估算费用，只显示，不扣费" raw content-class="space-y-2 text-sm">
        <template #info>
          <p>每天从 Anthropic 的官方价格页同步一次。失败或疑似改版时保留原来的价格。其他厂商的模型（GPT、Grok 等）没有官方价可同步，在下面手动设价。</p>
        </template>
        <template #actions>
          <Button variant="outline" size="sm" :disabled="syncing || !view" @click="sync">
            <RefreshCw :class="syncing && 'animate-spin'" />立即同步
          </Button>
        </template>
        <div v-for="s in sources" :key="s.vendor" class="flex flex-wrap items-center gap-x-3 gap-y-1">
          <DotBadge :tone="s.ok ? 'success' : 'danger'">{{ s.ok ? '正常' : '失败' }}</DotBadge>
          <a :href="s.url" target="_blank" rel="noopener noreferrer" class="underline-offset-4 hover:underline">{{ vendorLabel(s.vendor) }}</a>
          <span class="text-muted-foreground">
            <template v-if="s.ok">读出 {{ s.prices }} 个价格</template>
            <template v-else>{{ s.error }}</template>
          </span>
          <span class="text-muted-foreground">{{ s.success_at ? `${fmtAgo(s.success_at)}同步成功` : '还没有成功过' }}</span>
        </div>
        <p v-if="view && !sources.length" class="text-muted-foreground">
          还没有同步过{{ view.auto_sync ? '，服务启动后会自动同步' : '' }}。
        </p>
        <p v-if="view && !view.auto_sync" class="text-xs text-muted-foreground">自动同步已关闭（CODEX2API_PRICE_SYNC=off），需要时点"立即同步"。</p>
      </SettingCard>

      <!-- 用量口径和成本折算是同一个设置（用量口径），拆成两张卡片：前者决定 token 怎么算，后者是 credit 和倍率；共用保存栏 -->
      <SettingCard v-if="form" title="用量口径" description="记进用量、报给下游的 token 怎么算">
        <template #info>
          <p>Kiro 在每个请求里自带系统提示（新模型约 1.9K token，4.5 代约 4.1K）。Claude 模型上游只报上下文占用百分比，按它折算的输入含这部分；扣除后记进用量和报给下游的输入和官方 API 一致。</p>
          <p>每个模型第一次用到时，用号池里的账号发一条极短的请求测出系统提示的大小，之后每天重测。测量请求记进用量，密钥显示为"系统提示测量"。</p>
          <p>Kiro 上游自己做缓存，但不报 Claude 模型的缓存读写数。模拟提示缓存按官方规则（客户端的缓存断点、5 分钟或 1 小时过期、按 API Key 共享）算出缓存读取和写入，报给下游、按缓存价算费用；客户端没写缓存断点的请求按官方规则不缓存。</p>
        </template>
        <SettingRow label="扣除 Kiro 系统提示" description="输入 token 不含 Kiro 自带的系统提示" input-id="mt-deduct">
          <Switch id="mt-deduct" v-model="form.deduct" />
        </SettingRow>
        <!-- 已测出的系统提示：附属于上面的开关，浅底框和设置行区分 -->
        <div v-if="form.deduct" class="py-4 text-xs first:pt-0 last:pb-0">
          <div class="rounded-md bg-muted/50 px-3 py-2.5">
            <template v-if="metering?.overheads.length">
              <div class="mb-1.5 text-muted-foreground">已测出的系统提示（token）</div>
              <dl class="grid grid-cols-[minmax(0,1fr)_auto_auto] gap-x-4 gap-y-1 tabular-nums">
                <template v-for="o in metering.overheads" :key="o.model">
                  <dt class="truncate">{{ o.model }}</dt>
                  <dd class="text-right">{{ fmtNum(o.tokens) }}</dd>
                  <dd class="text-right text-muted-foreground">{{ fmtAgo(o.measured_at) }}</dd>
                </template>
              </dl>
            </template>
            <p v-else class="text-muted-foreground">还没测过，模型第一次用到时自动测量</p>
          </div>
        </div>
        <SettingRow label="模拟提示缓存" description="按官方规则报缓存读写" input-id="mt-cache">
          <Switch id="mt-cache" v-model="form.cache" />
        </SettingRow>
      </SettingCard>

      <SettingCard v-if="form" title="成本折算" description="credit 折合美元、下游计费和按 credit 对齐">
        <template #info>
          <p>Credit 单价用来把 credit 折合成美元，悬停 credit 时显示。Kiro 付费套餐里的 credit 是 $0.02（如 Pro $20 含 1000），加购的是 $0.04；加购用得多的可以设成两者之间。按当前单价算。</p>
          <p>下游倍率只给管理员看成本：下游计费 = 官方价费用 × 倍率，只在管理端显示，不扣费；按当前倍率算，改倍率后历史记录也按新倍率显示。</p>
          <p>按 credit 对齐用自己的对齐倍率（下游实际收费的倍率），和下游倍率分开：请求结束后按实际扣的 credit 调整缓存读取、写入和普通输入的分配（总量不变），让官方价费用 × 对齐倍率 = credit × 单价，下游按这个倍率计费时每条记录都和 credit 折算一致。每条记录存下对齐时的倍率和单价，之后改设置不影响已有记录。开着时报给下游的缓存读写不再是官方口径，缓存命中率也跟着变。输出多的请求（Kiro 按输出扣的 credit 折合官方输出价的约两成，对齐倍率低于这个比例时补不上）、输入很少或新增内容远多于已缓存部分的请求调到极限也对不齐，用量页会标出来。</p>
        </template>
        <SettingRow label="Credit 单价" description="悬停 credit 时折合成美元，留空不折合" input-id="mt-credit-price">
          <UnitInput id="mt-credit-price" v-model="form.creditPrice" unit="美元" :min="0" :max="100" :step="0.001" label="Credit 单价" />
        </SettingRow>
        <SettingRow label="下游倍率" description="给管理员看的下游计费，留空不显示" input-id="mt-rate">
          <UnitInput id="mt-rate" v-model="form.rate" unit="倍" :min="0" :max="100" :step="0.01" label="下游倍率" />
        </SettingRow>
        <SettingRow
          label="缓存读写按 credit 对齐"
          :description="canAlign ? '按对齐倍率收费时等于 credit 折算' : '要先设 Credit 单价'"
          input-id="mt-align"
        >
          <Switch id="mt-align" v-model="form.align" :disabled="!canAlign && !form.align" />
        </SettingRow>
        <!-- 对齐倍率只在打开对齐时出现 -->
        <SettingRow v-if="form.align" label="对齐倍率" description="下游实际按官方价收费的倍率，如 0.1" input-id="mt-align-rate">
          <UnitInput id="mt-align-rate" v-model="form.alignRate" unit="倍" :min="0" :max="100" :step="0.01" label="对齐倍率" />
        </SettingRow>
      </SettingCard>
    </SettingGrid>

    <SettingCard title="模型价格" description="单价为美元每百万 token" raw content-class="px-0">
      <template #info>
        <p>号池里的模型按家族列出，各档位同价，推理 Token 按输出价算。缓存写入是 5 分钟档的价格，悬停看 1 小时档。</p>
        <p>手动价优先于官方价；没有价格的模型不计费用，设价后之前的调用记录会补算，已算过的不变。</p>
      </template>
      <!-- 窄屏：卡片列表（只列有价格的，没有价格的在最下面排成标签） -->
      <div class="divide-y border-t sm:hidden">
        <div v-for="row in rows" :key="row.model" class="flex items-start gap-3 px-6 py-3">
          <div class="min-w-0 flex-1 space-y-1">
            <div class="flex flex-wrap items-center gap-x-2">
              <span class="text-sm break-all">{{ row.model }}</span>
              <span class="text-xs text-muted-foreground">{{ sourceText(row) }}</span>
            </div>
            <div v-if="row.price" class="text-xs tabular-nums">
              输入 {{ fmtRate(current(row.price.price).input) }} · 写入 {{ fmtRate(cacheRates(current(row.price.price)).write) }} · 读取
              {{ fmtRate(cacheRates(current(row.price.price)).read) }} · 输出 {{ fmtRate(current(row.price.price).output) }}
            </div>
            <div v-if="note(row)" class="text-xs text-muted-foreground">{{ note(row) }}</div>
            <div v-if="tiersOf(row)" class="text-xs text-muted-foreground">{{ tiersOf(row) }}</div>
          </div>
          <div class="-mr-1 flex shrink-0">
            <IconAction label="设置价格" @click="edit(row)"><Pencil /></IconAction>
            <IconAction
              v-if="row.price?.source === 'manual'"
              :label="row.official ? '恢复官方价' : '删除手动价'"
              tone="warning"
              :disabled="busy === row.model"
              @click="revert(row)"
            >
              <RotateCcw />
            </IconAction>
          </div>
        </div>
        <p v-if="view && !rows.length" class="px-4 py-8 text-center text-sm text-muted-foreground">{{ emptyText }}</p>
      </div>

      <!-- 宽屏：表格（只列有价格的） -->
      <div class="hidden border-t sm:block">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead class="w-full pl-6">模型</TableHead>
              <TableHead class="text-right">输入</TableHead>
              <TableHead class="text-right whitespace-nowrap">缓存写入</TableHead>
              <TableHead class="text-right whitespace-nowrap">缓存读取</TableHead>
              <TableHead class="text-right">输出</TableHead>
              <TableHead>来源</TableHead>
              <TableHead class="px-6 text-center">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow v-for="row in rows" :key="row.model">
              <TableCell class="pl-6">
                <div class="break-all">{{ row.model }}</div>
                <div v-if="note(row)" class="text-xs text-muted-foreground">{{ note(row) }}</div>
                <div v-if="tiersOf(row)" class="text-xs text-muted-foreground">{{ tiersOf(row) }}</div>
              </TableCell>
              <template v-if="row.price">
                <TableCell class="text-right tabular-nums">{{ fmtRate(current(row.price.price).input) }}</TableCell>
                <TableCell class="text-right tabular-nums" :title="`1 小时写入 ${fmtRate(cacheRates(current(row.price.price)).write1h)}`">
                  {{ fmtRate(cacheRates(current(row.price.price)).write) }}
                </TableCell>
                <TableCell class="text-right tabular-nums">{{ fmtRate(cacheRates(current(row.price.price)).read) }}</TableCell>
                <TableCell class="text-right tabular-nums">{{ fmtRate(current(row.price.price).output) }}</TableCell>
              </template>
              <TableCell class="whitespace-nowrap">{{ sourceText(row) }}</TableCell>
              <TableCell class="px-6">
                <div class="flex justify-center gap-0.5">
                  <IconAction label="设置价格" @click="edit(row)"><Pencil /></IconAction>
                  <IconAction
                    v-if="row.price?.source === 'manual'"
                    :label="row.official ? '恢复官方价' : '删除手动价'"
                    tone="warning"
                    :disabled="busy === row.model"
                    @click="revert(row)"
                  >
                    <RotateCcw />
                  </IconAction>
                </div>
              </TableCell>
            </TableRow>
            <TableEmpty v-if="view && !rows.length" :colspan="7">{{ emptyText }}</TableEmpty>
          </TableBody>
        </Table>
      </div>

      <!-- 没有价格的模型：排成标签（同模型列表卡片里的对外模型），点一下打开设价弹窗；设了价就进上面的表格 -->
      <div v-if="unpriced.length" class="space-y-2 border-t px-6 pt-4">
        <div class="flex items-baseline justify-between gap-3 text-sm">
          没有价格
          <span class="text-xs text-muted-foreground tabular-nums">{{ unpriced.length }} 个，不计费用</span>
        </div>
        <div class="flex flex-wrap gap-1.5">
          <button
            v-for="row in unpriced"
            :key="row.model"
            type="button"
            class="inline-flex cursor-pointer items-center rounded-md border px-2 py-0.5 text-xs outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50"
            :title="tiersOf(row) ? `${tiersOf(row)}；点击设置价格` : `点击设置 ${row.model} 的价格`"
            @click="edit(row)"
          >
            {{ row.model }}
          </button>
        </div>
      </div>
    </SettingCard>

    <PriceDialog v-model:open="dialogOpen" :row="editing" @saved="(v) => (view = v)" />
    <UnsavedBar :dirty="dirty" :saving="saving" :problem="problem" @save="saveMetering" @discard="discardMetering" />
  </div>
</template>
