// 降智检测：账号页的进度轮询、结果判读和检测设置的记忆。
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { api, type QuizJob, type QuizOutcome, type QuizResult, type QuizState } from '@/api/client'

export const outcomeLabels: Record<QuizOutcome, string> = { correct: '答对', wrong: '答错', failed: '失败' }
export const outcomeTones = { correct: 'success', wrong: 'danger', failed: 'muted' } as const

// 推理偏短：有效回答（答对或答错）的推理 Token 不到同一次检测里同一道题中位数的 1/3（中位数要有 3 条以上才算）。
export function isShort(r: QuizResult): boolean {
  return r.outcome !== 'failed' && !!r.reasoning_median && r.reasoning_tokens * 3 < r.reasoning_median
}

// suspicion 判读账号最近的答题（新的在前）：最近 3 次有效回答里至少 2 次答错，或其中有推理偏短的，算疑似降智，返回原因；
// 否则为空。只是提示，不下结论。
export function suspicion(results: QuizResult[]): string {
  const valid = results.filter((r) => r.outcome !== 'failed').slice(0, 3)
  const wrong = valid.filter((r) => r.outcome === 'wrong').length
  if (wrong >= 2) return `最近 ${valid.length} 次答错 ${wrong} 次`
  const short = valid.filter(isShort).length
  if (short) return `最近 ${valid.length} 次有 ${short} 次推理偏短`
  return ''
}

// answerSummary 取回答的第一句话（第一个非空行）做摘要：去掉标题、引用、列表的前缀和加粗、行内代码、公式的标记，
// 回答一般先给结论（"最少需要取出 **29 个**糖果。"），一眼能看出答了什么。
export function answerSummary(answer: string): string {
  const line = answer.split('\n').find((l) => l.trim()) ?? ''
  return line
    .trim()
    .replace(/^(?:#{1,6}\s+|>\s*|[-*+]\s+|\d+[.)]\s+)+/, '')
    .replace(/\*\*|__|`|\\[()[\]]|\$/g, '')
    .trim()
}

// running 报告检测是否还在进行。
export const running = (job: QuizJob | null | undefined): job is QuizJob => !!job && !job.finished_at

// useQuiz 取降智检测的状态（/api/admin/quiz）：挂载时取一次，检测进行中每 2 秒刷新一次（页面隐藏时暂停），
// 检测从进行中变成结束时调用 onFinished。拉取失败静默忽略，下次再试。
export function useQuiz(onFinished: (job: QuizJob) => void) {
  const state = ref<QuizState>({ job: null, questions: [], recent: {} })
  let timer: number | undefined
  let wasRunning = false

  async function refresh() {
    try {
      const s = await api.get<QuizState>('/api/admin/quiz')
      state.value = { job: s.job ?? null, questions: s.questions ?? [], recent: s.recent ?? {} }
    } catch {
      // 检测状态拉取失败不打断页面，下次轮询再试。
    }
    const now = running(state.value.job)
    if (wasRunning && !now && state.value.job) onFinished(state.value.job)
    wasRunning = now
    schedule()
  }
  function schedule() {
    clearTimeout(timer)
    timer = undefined
    if (running(state.value.job) && !document.hidden) timer = window.setTimeout(refresh, 2000)
  }
  function onVisibility() {
    if (!document.hidden) refresh()
    else schedule()
  }
  // started 记下刚开始的检测并开始轮询。
  function started(job: QuizJob) {
    state.value = { ...state.value, job }
    wasRunning = true
    schedule()
  }

  onMounted(() => {
    refresh()
    document.addEventListener('visibilitychange', onVisibility)
  })
  onUnmounted(() => {
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onVisibility)
  })

  const job = computed(() => state.value.job)
  // pending 是还没答完的账号：running 正在答，queued 排队。
  const pending = computed(() => {
    const m = new Map<number, 'running' | 'queued'>()
    const j = state.value.job
    if (!running(j)) return m
    for (const id of j.queued) m.set(id, 'queued')
    for (const id of j.running) m.set(id, 'running')
    return m
  })
  const recentOf = (id: number) => state.value.recent[String(id)] ?? []
  // any 报告有没有任何答题记录或进行中的检测（账号表据此显示"降智检测"列）。
  const any = computed(() => running(state.value.job) || Object.keys(state.value.recent).length > 0)
  return { state, job, pending, recentOf, any, refresh, started }
}

// 检测弹窗的选择记在浏览器本地，下次打开沿用（模型不在可选范围时回到默认）。
export interface QuizPrefs {
  questions: string[]
  model: string
  effort: string
  runs: number
}
const prefsKey = 'codex2api_quiz_prefs'
export function loadQuizPrefs(): Partial<QuizPrefs> {
  try {
    return JSON.parse(localStorage.getItem(prefsKey) ?? '{}') as Partial<QuizPrefs>
  } catch {
    return {}
  }
}
export function saveQuizPrefs(p: QuizPrefs) {
  try {
    localStorage.setItem(prefsKey, JSON.stringify(p))
  } catch {
    // 存不了就只在本次页面内生效
  }
}
