// 费用和单价的显示。费用按十亿分之一美元存整数，单价按百万分之一美元每百万 token 存整数。
import type { PriceBand, PriceBandName, PriceRates, PriceRow, PriceSource } from '@/api/client'

// fmtCost 格式化费用：1 美元以上保留两位小数；以下保留两位有效数字（precise 时四位，算式里用），如 $0.00039；
// 不到百万分之一美元写成 <$0.000001；没算过为 —。
export function fmtCost(nanos: number | null | undefined, precise = false): string {
  if (nanos == null) return '—'
  const usd = nanos / 1e9
  if (usd === 0) return '$0'
  if (usd >= 1) return '$' + usd.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
  if (usd < 1e-6) return '<$0.000001'
  return '$' + Number(usd.toPrecision(precise ? 4 : 2)).toString()
}

// fmtRate 格式化每百万 token 的单价，如 $0.075、$3。
export function fmtRate(micro: number | null | undefined): string {
  if (micro == null) return '—'
  return '$' + Number((micro / 1e6).toFixed(6)).toString()
}

// cacheRates 返回实际用的缓存读取、30 分钟写入、12 小时写入单价：没有单独价格的按输入价（和服务端一致）。
export function cacheRates(p: PriceRates) {
  return {
    read: p.cache_read ?? p.input,
    write: p.cache_write ?? p.input,
    writeLong: p.cache_write_long ?? p.input,
  }
}

// bandNames 是计价档位的显示名，按管理端显示的顺序。
export const bandNames: Record<PriceBandName, string> = { standard: '标准', flex: 'Flex', fast: 'Fast', ultrafast: 'Ultrafast' }
export const bandOrder = Object.keys(bandNames) as PriceBandName[]

// bandOf 把请求的服务档位换成计价档位（和服务端一致）：没写、auto、default、standard 是标准，priority、fast 是
// Fast；认不出的为 null（不计价）。
export function bandOf(tier: string): PriceBandName | null {
  switch (tier.trim().toLowerCase()) {
    case '':
    case 'auto':
    case 'default':
    case 'standard':
      return 'standard'
    case 'flex':
      return 'flex'
    case 'fast':
    case 'priority':
      return 'fast'
    case 'ultrafast':
      return 'ultrafast'
  }
  return null
}

// tierLabel 是用量里服务档位的显示：标准档为空串，认得的写档位名（priority 写 Fast），认不出的原样。
export function tierLabel(tier: string | undefined): string {
  if (!tier) return ''
  const band = bandOf(tier)
  if (band === 'standard') return ''
  return band ? bandNames[band] : tier
}

// refOf 返回价格页一行按哪个模型计价，不是时为空串。
export const refOf = (row: PriceRow) => row.manual?.price.ref ?? ''

// effectiveBand 返回价格页一行在一个档位上生效的价格和来源：按别的模型计价时是那个模型的价格（来源 ref），否则
// 手动价优先，没有时为官方价；都没有为 null。
export function effectiveBand(row: PriceRow, band: PriceBandName): { band: PriceBand; source: PriceSource | 'ref' } | null {
  if (refOf(row)) {
    const b = row.ref?.price[band]
    return b ? { band: b, source: 'ref' } : null
  }
  const manual = row.manual?.price[band]
  if (manual) return { band: manual, source: 'manual' }
  const official = row.official?.price[band]
  return official ? { band: official, source: 'official' } : null
}

// sumCost 合计若干项费用；全部没算过时为 null。
export function sumCost(values: (number | null | undefined)[]): number | null {
  let total: number | null = null
  for (const v of values) if (v != null) total = (total ?? 0) + v
  return total
}
