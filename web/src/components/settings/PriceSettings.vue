<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Pencil, RefreshCw, RotateCcw } from '@lucide/vue'
import { toast } from 'vue-sonner'
import { api, errorMessage, type MeteringView, type PriceRow, type PriceSourceStatus, type PricesView } from '@/api/client'
import { bandNames, bandOrder, cacheRates, effectiveBand, fmtRate, refOf } from '@/lib/cost'
import { setMetering } from '@/lib/metering'
import { toastError } from '@/lib/toast'
import { fmtAgo } from '@/lib/utils'
import { Button } from '@/components/ui/button'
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

// 价格：上面是官方价格页的同步状态（可立即同步）和下游计费倍率（用量口径设置，用保存栏保存）；下面是号池里各模型的
// 价格，有价格的列成表格（标准档、短上下文的单价），没有价格的排成标签，点一行打开价格弹窗看各档位、手动设价或按
// 其他模型计价，手动价可恢复官方价。价格只用来估算用量的费用，不扣费。
const router = useRouter()
const view = ref<PricesView | null>(null)
const loadError = ref('')
const syncing = ref(false)
const busy = ref('')
const editing = ref<PriceRow | null>(null)
const dialogOpen = ref(false)

const vendorLabels: Record<string, string> = { openai: 'OpenAI' }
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
  rate: number
}
const form = ref<MeteringForm | null>(null)
const saved = ref('')
const saving = ref(false)
const dirty = computed(() => !!form.value && JSON.stringify(form.value) !== saved.value)
const problem = computed(() => {
  const f = form.value
  if (!f) return ''
  if (!Number.isNaN(f.rate) && !(f.rate >= 0 && f.rate <= 100)) return '下游倍率应在 0～100，留空表示不设'
  return ''
})
function applyMetering(v: MeteringView) {
  const r = v.settings.downstream_rate
  form.value = { rate: r > 0 ? r : NaN }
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
        downstream_rate: Number.isNaN(f.rate) ? 0 : f.rate,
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
// 删除手动价（含按其他模型计价）：有官方价时恢复官方价，没有时这个模型之后不再计费。
const revertLabel = (row: PriceRow) => (row.official ? '恢复官方价' : refOf(row) ? '取消参照' : '删除手动价')
async function revert(row: PriceRow) {
  busy.value = row.model
  try {
    view.value = await api.del<PricesView>(`/api/admin/prices/${encodeURIComponent(row.model)}`)
  } catch (e) {
    toastError(`${revertLabel(row)}失败：${row.model}`, e)
  } finally {
    busy.value = ''
  }
}

// 有价格（任一档位）的列进表格，没有价格的排成标签（点一下设价），各自按名字排。
const allRows = computed(() => [...(view.value?.models ?? [])].sort((a, b) => a.model.localeCompare(b.model)))
const priced = (r: PriceRow) => bandOrder.some((b) => effectiveBand(r, b))
const rows = computed(() => allRows.value.filter(priced).map((row) => ({ row, rates: standardRates(row), note: note(row) })))
const unpriced = computed(() => allRows.value.filter((r) => !priced(r)))
// 弹窗里可参照的模型分组用：号池里的模型名。
const poolModels = computed(() => allRows.value.filter((r) => r.ids.length).map((r) => r.model))

// standardRates 是表格里显示的单价：标准档、短上下文；没有标准档时为 null。图片模型的输出是图片的输出价（文字没有
// 输出）。
function standardRates(row: PriceRow) {
  const b = effectiveBand(row, 'standard')?.band
  if (!b) return null
  const img = imageRates(row)
  return { ...b, ...cacheRates(b), ...(img ? { output: img.output } : {}) }
}
// imageRates 是图片模型的图片单价（只有官方价有，按别的模型计价时是那个模型的），不是图片模型时为 undefined。
const imageRates = (row: PriceRow) => (refOf(row) ? row.ref?.price.image : row.official?.price.image)
const kTokens = (n: number) => `${Math.round(n / 1000)}K`
// 模型名下面的补充说明：按其他模型计价、用的是别的型号的官方价（别名、快照）、标准之外有哪些档位、长上下文加价、
// 号池里已经没有。
function note(row: PriceRow): string {
  const parts: string[] = []
  const official = row.official
  if (refOf(row)) parts.push(`按 ${refOf(row)} 计价`)
  else if (official && official.model !== row.model) parts.push(`按 ${official.model} 的官方价`)
  const img = imageRates(row)
  if (img) parts.push(`图片输入 ${fmtRate(img.input)} · 读取 ${fmtRate(img.cache_read ?? img.input)}`)
  const others = bandOrder.filter((b) => b !== 'standard' && effectiveBand(row, b)).map((b) => bandNames[b])
  const long = effectiveBand(row, 'standard')?.band.long
  const tail = [others.join('、'), long ? `超过 ${kTokens(long.threshold)} 加价` : ''].filter(Boolean).join(' · ')
  if (tail) parts.push(tail)
  if (!row.ids.length) parts.push('号池里没有这个模型')
  return parts.join('；')
}
function sourceText(row: PriceRow): string {
  return refOf(row) ? '参照' : row.manual ? '手动' : '官方'
}
// 没有价格的标签的悬停说明。
function chipTitle(row: PriceRow): string {
  if (refOf(row)) return `按 ${refOf(row)} 计价，它现在没有价格；点击修改`
  return row.ids.length ? `点击设置 ${row.model} 的价格` : '号池里没有这个模型；点击设置价格'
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
          <p>每天从 OpenAI 的官方价格页同步一次，失败或疑似改版时保留原来的价格。价格页上没有的模型在下面手动设价。</p>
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

      <SettingCard v-if="form" title="下游计费" description="给管理员对比成本，不扣费">
        <template #info>
          <p>下游计费 = 官方价费用 × 倍率，只在管理端显示；按当前倍率算，改倍率后历史记录也按新倍率显示。</p>
        </template>
        <SettingRow label="下游倍率" description="留空不显示下游计费" input-id="mt-rate">
          <UnitInput id="mt-rate" v-model="form.rate" unit="倍" :min="0" :max="100" :step="0.01" label="下游倍率" />
        </SettingRow>
      </SettingCard>
    </SettingGrid>

    <SettingCard title="模型价格" description="单价为美元每百万 token" raw content-class="px-0">
      <template #info>
        <p>表格是标准档、短上下文的单价，缓存写入是 30 分钟档 / 12 小时档；点一行看 Flex、Fast 等档位和长上下文价。</p>
        <p>请求按它写的服务档位（service_tier）计价，推理 Token 按输出价算，联网搜索按官方价另算。</p>
        <p>图片模型（如 gpt-image-2）的输入分文字和图片两种单价，表格里是文字的，图片的写在模型名下面；输出全是图片。</p>
        <p>手动价优先于官方价，没设的档位用官方价；没有价格的模型或档位不计费用，设价后之前的调用记录会补算，已算过的不变。</p>
        <p>官方没有价格的模型（如 codex-auto-review）可以按其他模型计价，跟着那个模型的价格变。</p>
      </template>
      <!-- 窄屏：卡片列表（只列有价格的，没有价格的在最下面排成标签） -->
      <div class="divide-y border-t sm:hidden">
        <div v-for="{ row, rates, note: text } in rows" :key="row.model" class="flex cursor-pointer items-start gap-3 px-6 py-3" @click="edit(row)">
          <div class="min-w-0 flex-1 space-y-1">
            <div class="flex flex-wrap items-center gap-x-2">
              <span class="text-sm break-all">{{ row.model }}</span>
              <span class="text-xs text-muted-foreground">{{ sourceText(row) }}</span>
            </div>
            <div v-if="rates" class="text-xs tabular-nums">
              输入 {{ fmtRate(rates.input) }} · 写入 {{ fmtRate(rates.write) }} / {{ fmtRate(rates.writeLong) }} · 读取
              {{ fmtRate(rates.read) }} · 输出 {{ fmtRate(rates.output) }}
            </div>
            <div v-if="text" class="text-xs text-muted-foreground">{{ text }}</div>
          </div>
          <div class="-mr-1 flex shrink-0">
            <IconAction label="价格明细" @click.stop="edit(row)"><Pencil /></IconAction>
            <IconAction
              v-if="row.manual"
              :label="revertLabel(row)"
              tone="warning"
              :disabled="busy === row.model"
              @click.stop="revert(row)"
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
              <TableHead class="text-right whitespace-nowrap" title="30 分钟档 / 12 小时档">缓存写入</TableHead>
              <TableHead class="text-right whitespace-nowrap">缓存读取</TableHead>
              <TableHead class="text-right">输出</TableHead>
              <TableHead>来源</TableHead>
              <TableHead class="px-6 text-center">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow v-for="{ row, rates, note: text } in rows" :key="row.model" class="cursor-pointer" @click="edit(row)">
              <TableCell class="pl-6">
                <div class="break-all">{{ row.model }}</div>
                <div v-if="text" class="text-xs text-muted-foreground">{{ text }}</div>
              </TableCell>
              <TableCell class="text-right tabular-nums">{{ fmtRate(rates?.input) }}</TableCell>
              <TableCell class="text-right tabular-nums whitespace-nowrap">
                {{ rates ? `${fmtRate(rates.write)} / ${fmtRate(rates.writeLong)}` : '—' }}
              </TableCell>
              <TableCell class="text-right tabular-nums">{{ fmtRate(rates?.read) }}</TableCell>
              <TableCell class="text-right tabular-nums">{{ fmtRate(rates?.output) }}</TableCell>
              <TableCell class="whitespace-nowrap">{{ sourceText(row) }}</TableCell>
              <TableCell class="px-6">
                <div class="flex justify-center gap-0.5">
                  <IconAction label="价格明细" @click.stop="edit(row)"><Pencil /></IconAction>
                  <IconAction
                    v-if="row.manual"
                    :label="revertLabel(row)"
                    tone="warning"
                    :disabled="busy === row.model"
                    @click.stop="revert(row)"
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
            :title="chipTitle(row)"
            @click="edit(row)"
          >
            {{ row.model }}
          </button>
        </div>
      </div>
    </SettingCard>

    <PriceDialog v-model:open="dialogOpen" :row="editing" :targets="view?.targets ?? []" :pool="poolModels" @saved="(v) => (view = v)" />
    <UnsavedBar :dirty="dirty" :saving="saving" :problem="problem" @save="saveMetering" @discard="discardMetering" />
  </div>
</template>
