import { computed, ref, watch, type Ref } from 'vue'

// 列表分页：每页条数默认 10（同 shadcn 数据表格），可选 10 / 20 / 50 / 100，每个页面各自记在浏览器本地
// （读写失败，如隐私模式，用默认值）。分页栏见 TablePagination。

export const pageSizes = [10, 20, 50, 100]

// usePageSize 读写一个页面的每页条数。
export function usePageSize(storageKey: string): Ref<number> {
  let initial = 10
  try {
    const v = Number(localStorage.getItem(storageKey))
    if (pageSizes.includes(v)) initial = v
  } catch {
    // 读不了用默认值
  }
  const size = ref(initial)
  watch(size, (n) => {
    try {
      localStorage.setItem(storageKey, String(n))
    } catch {
      // 存不了只影响下次打开的默认值，忽略
    }
  })
  return size
}

// usePaged 在浏览器里给一次取全的列表分页（账号、密钥、代理）：列表变短时页码收回到最后一页，改每页条数时回到第 1 页。
export function usePaged<T>(items: Ref<T[]>, storageKey: string) {
  const pageSize = usePageSize(storageKey)
  const page = ref(1)
  const pages = computed(() => Math.max(1, Math.ceil(items.value.length / pageSize.value)))
  watch(pages, (n) => {
    if (page.value > n) page.value = n
  })
  watch(pageSize, () => (page.value = 1))
  const pageItems = computed(() => items.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value))
  return { page, pageSize, pages, pageItems }
}
