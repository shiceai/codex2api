<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, type Price, type PriceBand, type PriceBandName, type PriceRates, type PriceRow, type PricesView, type PriceTarget } from '@/api/client'
import { bandNames, bandOrder, cacheRates, effectiveBand, fmtRate, refOf } from '@/lib/cost'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectGroup, SelectItem, SelectLabel, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select'
import BaseDialog from '@/components/BaseDialog.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'

// 一个模型的价格，两种设法：
// - 自己填：分段控件切换档位，并排显示短、长上下文的单价（美元每百万 token）。每格填着这一档生效的价格（手动价，
//   没有时官方价；按别的模型计价时是那个模型的价格）；改过的档位整档存成手动价，没改的沿用原来的；清空一档表示这一档
//   不设手动价。
// - 按其他模型：选一个有价格的模型（targets，号池里的排前面），各档位都用它的价格、跟着它变。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ row: PriceRow | null; targets: PriceTarget[]; pool: string[] }>()
const emit = defineEmits<{ saved: [view: PricesView] }>()

type Field = keyof PriceRates
const fields: { key: Field; label: string }[] = [
  { key: 'input', label: '输入' },
  { key: 'output', label: '输出' },
  { key: 'cache_read', label: '缓存读取' },
  { key: 'cache_write', label: '30 分钟写入' },
  { key: 'cache_write_long', label: '12 小时写入' },
]
type RatesForm = Record<Field, string>
// BandForm 是一个档位的表单：短、长上下文的单价，threshold 是长上下文的阈值（千 token）。
interface BandForm {
  short: RatesForm
  long: RatesForm
  threshold: string
}
// defaultThreshold 是没有长上下文价时阈值框里预填的值（千 token，官方价格页的阈值）。
const defaultThreshold = '272'

type Mode = 'own' | 'ref'
const mode = ref<Mode>('own')
const modeOptions: { value: Mode; label: string }[] = [
  { value: 'own', label: '自己填' },
  { value: 'ref', label: '按其他模型' },
]
const refModel = ref('')
const description = computed(() =>
  mode.value === 'ref'
    ? '保存后还没算费用的调用记录会补算。'
    : '单价为美元每百万 token。改过的档位存成手动价，优先于官方价；保存后还没算费用的调用记录会补算。',
)
const band = ref<PriceBandName>('standard')
const forms = ref<Record<PriceBandName, BandForm> | null>(null)
let initial: Record<PriceBandName, string> = { standard: '', flex: '', fast: '', ultrafast: '' }
const error = ref('')
const busy = ref(false)

const usd = (micro: number | undefined) => (micro == null ? '' : String(micro / 1e6))
function ratesForm(r: PriceRates | undefined): RatesForm {
  return Object.fromEntries(fields.map((f) => [f.key, usd(r?.[f.key])])) as RatesForm
}
function bandForm(b: PriceBand | undefined): BandForm {
  return { short: ratesForm(b), long: ratesForm(b?.long), threshold: b?.long ? String(b.long.threshold / 1000) : defaultThreshold }
}
watch(open, (o) => {
  if (!o || !props.row) return
  const row = props.row
  forms.value = Object.fromEntries(bandOrder.map((b) => [b, bandForm(effectiveBand(row, b)?.band)])) as Record<PriceBandName, BandForm>
  initial = Object.fromEntries(bandOrder.map((b) => [b, JSON.stringify(forms.value![b])])) as Record<PriceBandName, string>
  band.value = 'standard'
  mode.value = refOf(row) ? 'ref' : 'own'
  refModel.value = refOf(row)
  error.value = ''
})

// 可以参照的模型：去掉自己，号池里的排前面。
const choices = computed(() => props.targets.filter((t) => t.model !== props.row?.model))
const poolChoices = computed(() => choices.value.filter((t) => props.pool.includes(t.model)))
const otherChoices = computed(() => choices.value.filter((t) => !props.pool.includes(t.model)))
// refSummary 是选中的模型的价格概要：标准档的单价，另有哪些档位、长上下文加价。
const kTokens = (n: number) => `${Math.round(n / 1000)}K`
const refSummary = computed(() => {
  const p: Price | undefined = choices.value.find((t) => t.model === refModel.value)?.price
  if (!p) return null
  const std = p.standard
  const rates = std && { ...std, ...cacheRates(std) }
  const others = bandOrder.filter((b) => b !== 'standard' && p[b]).map((b) => bandNames[b])
  return {
    rates: rates
      ? `输入 ${fmtRate(rates.input)} · 写入 ${fmtRate(rates.write)} / ${fmtRate(rates.writeLong)} · 读取 ${fmtRate(rates.read)} · 输出 ${fmtRate(rates.output)}`
      : '没有标准档的价格',
    note: [others.length ? `另有 ${others.join('、')}` : '', std?.long ? `超过 ${kTokens(std.long.threshold)} 加价` : '']
      .filter(Boolean)
      .join(' · '),
  }
})

const bandOptions = bandOrder.map((b) => ({ value: b, label: bandNames[b] }))
const form = computed(() => forms.value?.[band.value])
const changed = (b: PriceBandName) => !!forms.value && JSON.stringify(forms.value[b]) !== initial[b]
const blank = (r: RatesForm) => fields.every((f) => r[f.key].trim() === '')
// sourceText 说明当前档位的价格从哪来、保存后会怎样。
const sourceText = computed(() => {
  const row = props.row
  const f = form.value
  if (!row || !f) return ''
  if (changed(band.value)) return blank(f.short) ? '保存后这一档不设手动价' : '保存后这一档按手动价'
  const src = effectiveBand(row, band.value)?.source
  if (src === 'ref') return `${refOf(row)} 的价格，保存后存成手动价`
  if (src === 'manual') return row.official?.price[band.value] ? '手动价，清空后用官方价' : '手动价'
  if (src === 'official') return '官方价'
  return '没有价格，这一档的请求不计费用'
})

// parseRates 读一组单价：输入、输出要填，其余空着按输入价；不是不小于 0 的数时报错。
function parseRates(r: RatesForm, what: string): PriceRates | string {
  const out: Record<string, number> = {}
  for (const f of fields) {
    const v = r[f.key].trim()
    if (v === '') {
      if (f.key === 'input' || f.key === 'output') return `${what}的输入和输出要填`
      continue
    }
    const n = Number(v)
    if (!Number.isFinite(n) || n < 0) return `${what}的${f.label}要是不小于 0 的数`
    out[f.key] = n
  }
  if (out.input === 0 && out.output === 0) return `${what}的输入和输出不能都是 0`
  return out as unknown as PriceRates
}
// parseBand 读一个档位，返回请求体里的这一档（单位美元）或错误说明。
function parseBand(b: PriceBandName, f: BandForm): Record<string, unknown> | string {
  const name = bandNames[b] + '档'
  const short = parseRates(f.short, name)
  if (typeof short === 'string') return short
  if (blank(f.long)) return { ...short }
  const long = parseRates(f.long, name + '长上下文')
  if (typeof long === 'string') return long
  const k = Number(f.threshold.trim())
  if (!Number.isFinite(k) || k <= 0) return `${name}长上下文的阈值要大于 0`
  return { ...short, long: { ...long, threshold: Math.round(k * 1000) } }
}

async function save() {
  const row = props.row
  if (!row || !forms.value) return
  if (mode.value === 'ref') {
    if (!refModel.value) {
      error.value = '选一个模型'
      return
    }
    return submit({ ref: refModel.value })
  }
  // 要存成手动价的档位：改过且没清空的，以及没改、原来就是手动价的（原来按别的模型计价时，预填的那个模型的价格
  // 也存成手动价）。
  const body: Record<string, unknown> = {}
  for (const b of bandOrder) {
    const f = forms.value[b]
    const src = effectiveBand(row, b)?.source
    const keep = changed(b) ? !blank(f.short) || !blank(f.long) : src === 'manual' || src === 'ref'
    if (!keep) continue
    const parsed = parseBand(b, f)
    if (typeof parsed === 'string') {
      band.value = b
      error.value = parsed
      return
    }
    body[b] = parsed
  }
  return submit(body)
}

// submit 保存手动价；body 为空时删除手动价（原来有的话）。
async function submit(body: Record<string, unknown>) {
  const row = props.row
  if (!row) return
  const path = `/api/admin/prices/${encodeURIComponent(row.model)}`
  busy.value = true
  error.value = ''
  try {
    if (Object.keys(body).length) emit('saved', await api.put<PricesView>(path, body))
    else if (row.manual) emit('saved', await api.del<PricesView>(path))
    open.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog
    v-model:open="open"
    :title="`${row?.model ?? ''} 的价格`"
    :description="description"
    size="lg"
  >
    <form v-if="form" class="grid gap-4" @submit.prevent="save">
      <SegmentedControl v-model="mode" :options="modeOptions" label="设法" hide-label class="justify-self-start" />
      <template v-if="mode === 'ref'">
        <div class="grid gap-2">
          <label for="price-ref" class="text-sm">按哪个模型计价</label>
          <Select v-model="refModel">
            <SelectTrigger id="price-ref" class="w-full">
              <SelectValue placeholder="选一个有价格的模型" />
            </SelectTrigger>
            <SelectContent>
              <SelectGroup v-if="poolChoices.length">
                <SelectLabel>号池里的模型</SelectLabel>
                <SelectItem v-for="t in poolChoices" :key="t.model" :value="t.model">{{ t.model }}</SelectItem>
              </SelectGroup>
              <SelectSeparator v-if="poolChoices.length && otherChoices.length" />
              <SelectGroup v-if="otherChoices.length">
                <SelectLabel>其他有价格的型号</SelectLabel>
                <SelectItem v-for="t in otherChoices" :key="t.model" :value="t.model">{{ t.model }}</SelectItem>
              </SelectGroup>
            </SelectContent>
          </Select>
          <p class="text-xs text-muted-foreground">各档位、长上下文和联网搜索都用它的价格，跟着它变</p>
        </div>
        <div v-if="refSummary" class="space-y-1 rounded-md bg-muted/50 px-3 py-2 text-xs">
          <div class="tabular-nums">{{ refSummary.rates }}</div>
          <div v-if="refSummary.note" class="text-muted-foreground">{{ refSummary.note }}</div>
        </div>
        <p v-else-if="refModel" class="text-xs text-muted-foreground">{{ refModel }} 现在没有价格，这个模型不计费用</p>
      </template>
      <template v-else>
        <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
          <SegmentedControl v-model="band" :options="bandOptions" label="档位" hide-label />
          <span class="text-xs text-muted-foreground">{{ sourceText }}</span>
        </div>
        <div class="grid grid-cols-[auto_1fr_1fr] items-center gap-x-3 gap-y-2 text-sm">
          <span />
          <span class="text-xs text-muted-foreground">短上下文</span>
          <span class="text-xs text-muted-foreground">长上下文</span>
          <template v-for="f in fields" :key="f.key">
            <label :for="`price-${f.key}`" class="whitespace-nowrap">{{ f.label }}</label>
            <Input
              :id="`price-${f.key}`"
              v-model="form.short[f.key]"
              inputmode="decimal"
              autocomplete="off"
              :placeholder="f.key === 'input' || f.key === 'output' ? '$' : '同输入'"
            />
            <Input
              v-model="form.long[f.key]"
              inputmode="decimal"
              autocomplete="off"
              :aria-label="`长上下文${f.label}`"
              :placeholder="f.key === 'input' || f.key === 'output' ? '同短上下文' : '同输入'"
            />
          </template>
        </div>
        <label class="flex flex-wrap items-center gap-1.5 text-sm">
          输入超过
          <Input v-model="form.threshold" class="h-7 w-16 px-2" inputmode="decimal" autocomplete="off" aria-label="长上下文阈值（千 token）" />
          K 整个请求按长上下文算
        </label>
        <p class="text-xs text-muted-foreground">缓存价空着按输入价算，长上下文空着按短上下文算；推理 Token 按输出价算。</p>
      </template>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
      <button type="submit" class="hidden" />
    </form>
    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button :disabled="busy" @click="save">保存</Button>
    </template>
  </BaseDialog>
</template>
