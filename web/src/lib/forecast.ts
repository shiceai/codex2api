// 容量预测（GET /api/admin/accounts/{id}/quota-forecast）的缓存：额度弹窗打开前先取（第一次显示就是最终高度），
// 弹窗里先显示缓存、再在后台更新；同一账号同时只发一个请求。
import { api, type QuotaForecast } from '@/api/client'

const reports = new Map<number, QuotaForecast[]>()
const pending = new Map<number, Promise<QuotaForecast[]>>()

// cachedForecast 返回账号上次查到的预测，没查过时为 undefined。
export function cachedForecast(id: number): QuotaForecast[] | undefined {
  return reports.get(id)
}

// loadForecast 查账号的预测并记进缓存；同一账号正在查时复用那个请求。
export function loadForecast(id: number): Promise<QuotaForecast[]> {
  let p = pending.get(id)
  if (!p) {
    p = api
      .get<{ forecasts: QuotaForecast[] }>(`/api/admin/accounts/${id}/quota-forecast`)
      .then((res) => {
        reports.set(id, res.forecasts)
        return res.forecasts
      })
      .finally(() => pending.delete(id))
    pending.set(id, p)
  }
  return p
}
