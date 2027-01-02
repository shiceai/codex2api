import type { RouteLocationRaw } from 'vue-router'
import type { OpsCheck, OpsCheckLevel, OpsDisk } from '@/api/client'

// 运维页的文案：体检项、后台任务。接口只给 id，名称和链接在这里，演示站和正式站共用。

// 体检项：名称和"去处理"的链接（没有链接的不显示）。
export const opsChecks: Record<string, { label: string; to?: RouteLocationRaw }> = {
  database: { label: '数据库' },
  disk: { label: '磁盘空间' },
  accounts: { label: '账号', to: '/accounts' },
  pool_pause: { label: '号池暂停', to: '/' },
  proxies: { label: '代理', to: '/proxies' },
  tasks: { label: '后台任务', to: { path: '/ops', query: { tab: 'tasks' } } },
  client_version: { label: '客户端版本' },
  notify: { label: '通知', to: { path: '/settings', query: { tab: 'notify' } } },
  admin_auth: { label: '管理口令' },
  migrations: { label: '数据库结构' },
}

export const checkLabel = (c: OpsCheck) => opsChecks[c.id]?.label ?? c.id

// 结论的排序（问题在前）和名称。
const levelRank: Record<OpsCheckLevel, number> = { error: 0, warn: 1, info: 2, ok: 3 }
export const levelText: Record<OpsCheckLevel, string> = { error: '错误', warn: '警告', info: '提示', ok: '正常' }
export const sortChecks = (list: OpsCheck[]) => [...list].sort((a, b) => levelRank[a.level] - levelRank[b.level])
// 需要处理的：警告和错误（提示不算）。
export const problems = (list: OpsCheck[]) => sortChecks(list.filter((c) => c.level === 'warn' || c.level === 'error'))

// 后台任务：名称、一行说明、对应的设置（有的才给）。
export const opsTasks: Record<string, { label: string; description: string; to?: RouteLocationRaw }> = {
  quota_refresh: { label: '额度刷新', description: '拉取各账号的模型额度和订阅', to: { path: '/settings', query: { tab: 'scheduling' } } },
  window_open: { label: '窗口开窗', description: '给空闲的额度窗口发短请求，让它开始计时', to: { path: '/settings', query: { tab: 'scheduling' } } },
  reset_credit: { label: '自动用卡', description: '额度用完或卡快到期时自动使用重置卡', to: { path: '/settings', query: { tab: 'scheduling' } } },
  proxy_check: { label: '代理测试', description: '测试启用的代理（没通过的每 5 分钟重测）', to: '/proxies' },
  usage_purge: { label: '用量清理', description: '删除超过保留期的用量记录', to: { path: '/settings', query: { tab: 'data' } } },
  price_sync: { label: '价格同步', description: '从官方价格页同步模型价格', to: { path: '/settings', query: { tab: 'prices' } } },
  update_check: { label: '新版本检查', description: '查 GitHub 上的新版本' },
  hub_version: { label: '官方版本检查', description: '查官方客户端的新版本，请求换用核对过的版本' },
}

// diskColor 是磁盘用量条的颜色，阈值和服务端体检一样：剩余不到 2% 或 200 MB 红，不到 10% 或 1 GB 黄，其余状态绿。
export function diskColor(d: OpsDisk): string {
  const ratio = d.total > 0 ? d.avail / d.total : 1
  if (ratio < 0.02 || d.avail < 200 * 2 ** 20) return 'var(--chart-failure)'
  if (ratio < 0.1 || d.avail < 2 ** 30) return 'var(--chart-warning)'
  return 'var(--status-good)'
}

export const deploymentText: Record<string, string> = { docker: 'Docker', systemd: 'systemd', binary: '直接运行' }

// fmtPercent 写百分比：小于 10 保留一位小数。null 写"不可用"。
export function fmtPercent(v: number | null | undefined): string {
  if (v == null) return '不可用'
  return v < 10 ? `${v.toFixed(1)}%` : `${Math.round(v)}%`
}
