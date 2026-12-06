// 账号分组和标签的公共逻辑：取分组列表、汇总账号上的标签。
import { api, type Account, type AccountGroup } from '@/api/client'

export async function fetchGroups(): Promise<AccountGroup[]> {
  return (await api.get<{ groups: AccountGroup[] }>('/api/admin/account-groups')).groups ?? []
}

// allTags 汇总账号上出现过的标签（不分大小写去重，保留先出现的写法），按名称排序：筛选、联想用。
export function allTags(accounts: Account[]): string[] {
  const seen = new Map<string, string>()
  for (const a of accounts) {
    for (const t of a.tags ?? []) {
      if (!seen.has(t.toLowerCase())) seen.set(t.toLowerCase(), t)
    }
  }
  return [...seen.values()].sort((x, y) => x.localeCompare(y, 'zh-CN'))
}

// hasTag 不分大小写判断账号有没有这个标签。
export function hasTag(a: Account, tag: string): boolean {
  const t = tag.toLowerCase()
  return (a.tags ?? []).some((x) => x.toLowerCase() === t)
}

// 标签的长度上限（和服务端一致），输入框据此限制。
export const tagMaxLength = 20
// 标签输入框的分隔符：逗号（标签里可以有空格）。
export const tagDelimiter = /[,，]+/
