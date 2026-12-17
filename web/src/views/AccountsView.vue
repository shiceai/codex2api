<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Brain, Check, Ellipsis, FileText, Gauge, Stethoscope, FolderInput, Folders, Minus, Network, RefreshCw, Tag, Tags, Trash2, Plus, Power, PowerOff, ShieldCheck } from '@lucide/vue'
import { toast, type ExternalToast } from 'vue-sonner'
import {
  api,
  isUnauthorized,
  errorMessage,
  ApiError,
  type Account,
  type AccountGroup,
  type AccountList,
  type AccountState,
  type ClientProfiles,
  type Proxy,
  type RecheckResult,
  type Concurrency,
  type WarmupState,
  type QuizJob,
  type QuizQuestion,
} from '@/api/client'
import { accountLabel, followDefault, planDefault } from '@/lib/plan'
import { fmtAgo } from '@/lib/utils'
import { allTags, fetchGroups, hasTag } from '@/lib/groups'
import { modelCount, modelOptions, resolvable } from '@/lib/models'
import { stickyActionCell, stickyActionHead, useColumnPrefs, type ColumnDef } from '@/lib/columns'
import { useLive } from '@/lib/live'
import { running, useQuiz } from '@/lib/quiz'
import { usePaged } from '@/lib/pagination'
import { useConfirm } from '@/lib/confirm'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Select, SelectContent, SelectGroup, SelectItem, SelectLabel, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Table, TableBody, TableCell, TableEmpty, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import ColumnSettings from '@/components/ColumnSettings.vue'
import CooldownBadge from '@/components/CooldownBadge.vue'
import PlanExpiryBadge from '@/components/PlanExpiryBadge.vue'
import QuotaCapBadge from '@/components/QuotaCapBadge.vue'
import PlanExhaustedBadge from '@/components/PlanExhaustedBadge.vue'
import AccountGroupPicker from '@/components/accounts/AccountGroupPicker.vue'
import AccountTagsPicker from '@/components/accounts/AccountTagsPicker.vue'
import LoadError from '@/components/LoadError.vue'
import PageActions from '@/components/PageActions.vue'
import PoolPauseAlert from '@/components/PoolPauseAlert.vue'
import StatusBadge from '@/components/StatusBadge.vue'
import WarmupBadge from '@/components/WarmupBadge.vue'
import IconAction from '@/components/IconAction.vue'
import PlanBadge from '@/components/PlanBadge.vue'
import QuotaSummary from '@/components/QuotaSummary.vue'
import AddAccountDialog from '@/components/accounts/AddAccountDialog.vue'
import AccountSheet from '@/components/accounts/AccountSheet.vue'
import AccountModelsDialog from '@/components/accounts/AccountModelsDialog.vue'
import AccountQuotaDialog from '@/components/accounts/AccountQuotaDialog.vue'
import AccountProxyPicker from '@/components/accounts/AccountProxyPicker.vue'
import AccountConcurrencyPicker from '@/components/accounts/AccountConcurrencyPicker.vue'
import ProbeDialog from '@/components/accounts/ProbeDialog.vue'
import QuizBankDialog from '@/components/accounts/QuizBankDialog.vue'
import QuizDialog from '@/components/accounts/QuizDialog.vue'
import QuizHistoryDialog from '@/components/accounts/QuizHistoryDialog.vue'
import QuizProgress from '@/components/accounts/QuizProgress.vue'
import QuizStrip from '@/components/accounts/QuizStrip.vue'
import AssignProxyDialog from '@/components/accounts/AssignProxyDialog.vue'
import BatchTagsDialog from '@/components/accounts/BatchTagsDialog.vue'
import GroupsDialog from '@/components/accounts/GroupsDialog.vue'
import TagsDialog from '@/components/accounts/TagsDialog.vue'
import SetGroupDialog from '@/components/accounts/SetGroupDialog.vue'
import QuotaSettingsDialog from '@/components/accounts/QuotaSettingsDialog.vue'
import SelectionBar from '@/components/SelectionBar.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'
import TablePagination from '@/components/TablePagination.vue'

const router = useRouter()
const route = useRoute()
const confirm = useConfirm()

const accounts = ref<Account[]>([])
// 宽屏表格的可选列：显示哪些、什么顺序在"显示列"里设置，存在浏览器本地。勾选框、账号和操作列固定。
// 账号列：邮箱（没有时是名称或凭据标识）后面是套餐胶囊，下面是标签（标签多少、长短不定，放在会伸缩的账号列里）。
// 名称、标识（详情里有）默认隐藏，常见宽度下表格放得下。
// 短值的列（分组、状态、额度、并发、代理、最近同步、模型数）居中；名称这类长文字靠左。
// 本地存储的键带版本：改默认的列和顺序时升级，让新默认生效（自己调过的要重新调一次）。
// 降智检测列只在有检测记录或检测进行中时出现（没用过这个功能的不占宽度），出现后放不下时表格横向滚动。
const columnDefs: ColumnDef[] = [
  { key: 'name', label: '名称', defaultVisible: false },
  { key: 'hint', label: '标识', defaultVisible: false },
  { key: 'group', label: '分组', defaultVisible: true },
  { key: 'status', label: '状态', defaultVisible: true },
  { key: 'quota', label: '额度', defaultVisible: true },
  { key: 'quiz', label: '降智检测', defaultVisible: true },
  { key: 'models', label: '模型', defaultVisible: true },
  { key: 'concurrency', label: '并发', defaultVisible: true },
  { key: 'proxy', label: '代理', defaultVisible: true },
  { key: 'synced', label: '最近同步', defaultVisible: true },
]
const columns = useColumnPrefs('codex2api_accounts_columns_v5', columnDefs)
const shownColumns = computed(() => columns.value.visible.filter((k) => k !== 'quiz' || quizAny.value))
// 实时并发：轮询 /api/admin/live，账号列显示"当前 / 上限"。离开页面自动停。
const live = useLive()
// 账号此刻进行中的生成请求数：/live 取到后以它为准（没有的账号就是 0），还没取到时用列表里带的快照。
function inFlightOf(a: Account): number {
  return live.loaded.value ? (live.inFlight.value[String(a.id)] ?? 0) : (a.in_flight ?? 0)
}
// 按套餐的默认并发上限（设置页 → 账号调度），账号没单独设置时按它的套餐取（defaultFor），followOf 是跟随它的写法。
const concurrencyDefaults = ref<Concurrency>({ plans: {}, other: 0 })
const defaultFor = (a: Account) => planDefault(concurrencyDefaults.value, a.tier)
const followOf = (a: Account) => followDefault(concurrencyDefaults.value, a)
// 账号此刻的新号预热情况：/live 取到后以它为准（不在表里就是没在预热），还没取到时用列表里带的快照。
function warmupOf(a: Account): WarmupState | undefined {
  return live.loaded.value ? live.warmup.value[String(a.id)] : a.warmup
}
// 账号此刻生效的并发上限：预热中是压低后的上限。
function limitOf(a: Account): number {
  return warmupOf(a)?.limit ?? (a.max_concurrency || defaultFor(a))
}
// 避让阈值（百分比，设置页 → 账号调度 → 额度），额度弹窗里标出低于它的窗口。
const lowQuota = ref(0)
// 后台刷新额度的间隔（秒），用来提示额度可能已过期。
const quotaRefresh = ref(0)
// 自动使用重置卡的全局开关，额度弹窗里账号跟随全局时显示。
const resetCreditAuto = ref(false)
// 列表加载失败的原因，显示在内容区顶部；操作结果用 Toast。
const loadError = ref('')
const busy = ref<number | null>(null)
// 加载失败又没有数据时只显示失败提示，不显示"还没有账号"。
const showList = computed(() => !loadError.value || accounts.value.length > 0)

// 账号分组（筛选、详情里改分组、批量设置分组）和所有账号上的标签（筛选、联想）。
const groups = ref<AccountGroup[]>([])
const tags = computed(() => allTags(accounts.value))

// 按状态筛选（和概览的号池状态一致，概览点过来时带 ?state=），按分组（?group=，none 是未分组）、标签（?tag=）、
// 模型（?model=，客户端里填的名字，家族名按任一档位算）筛选：
// 筛选写进地址，刷新后保持；勾选和批量操作只作用于筛出的账号。
type StateFilter = 'all' | AccountState
const stateLabels: Record<AccountState, string> = { ok: '正常', cooling: '冷却中', paused: '暂停', pending: '待处理' }
const stateKeys = Object.keys(stateLabels) as AccountState[]
const queryState = (v: unknown): StateFilter => (typeof v === 'string' && v in stateLabels ? (v as AccountState) : 'all')
const queryText = (v: unknown) => (typeof v === 'string' ? v : '')
const stateFilter = ref<StateFilter>(queryState(route.query.state))
// groupFilter：'' 不筛，'none' 未分组，其余是分组 ID；tagFilter：'' 不筛，其余是标签。
const groupFilter = ref(queryText(route.query.group))
const tagFilter = ref(queryText(route.query.tag))
const modelFilter = ref(queryText(route.query.model))
// 已经在账号页时点侧边栏的"账号"（地址去掉筛选）或从概览再点过来：组件不重建，跟着地址变。
watch(
  () => [route.query.state, route.query.group, route.query.tag, route.query.model],
  ([s, g, t, m]) => {
    stateFilter.value = queryState(s)
    groupFilter.value = queryText(g)
    tagFilter.value = queryText(t)
    modelFilter.value = queryText(m)
  },
)
// 分组被删掉、标签或模型没有账号再用后，地址里的条件不再生效，当作不筛（下拉框也显示"全部"）。
const activeGroup = computed(() =>
  groupFilter.value === 'none' || groups.value.some((g) => String(g.id) === groupFilter.value) ? groupFilter.value : '',
)
const activeTag = computed(() => tags.value.find((t) => t.toLowerCase() === tagFilter.value.toLowerCase()) ?? '')
// 模型选项来自所有账号的模型目录（含停用的）：只有停用账号能用的模型单独一组，没有账号有目录时不显示这个筛选。
const models = computed(() => modelOptions(accounts.value))
const usableModels = computed(() => models.value.filter((m) => m.enabled))
const disabledOnlyModels = computed(() => models.value.filter((m) => !m.enabled))
const activeModel = computed(() => models.value.find((m) => m.id === modelFilter.value))
const visible = computed(() =>
  accounts.value.filter(
    (a) =>
      (stateFilter.value === 'all' || a.state === stateFilter.value) &&
      (!activeGroup.value || String(a.group_id || 'none') === activeGroup.value) &&
      (!activeTag.value || hasTag(a, activeTag.value)) &&
      (!activeModel.value || resolvable(a.models, activeModel.value.id)),
  ),
)
// 选项只写名称，和用量页的分段控件一致（各类有几个看概览的号池状态）。
const stateOptions: { value: StateFilter; label: string }[] = [
  { value: 'all', label: '全部' },
  ...stateKeys.map((k) => ({ value: k as StateFilter, label: stateLabels[k] })),
]
// setFilter 改一个筛选条件并写进地址，勾选里去掉筛掉的账号。
function setFilter(key: 'state' | 'group' | 'tag' | 'model', v: string) {
  if (key === 'state') stateFilter.value = v as StateFilter
  else if (key === 'group') groupFilter.value = v
  else if (key === 'tag') tagFilter.value = v
  else modelFilter.value = v
  const empty = key === 'state' ? v === 'all' : !v
  router.replace({ query: { ...route.query, [key]: empty ? undefined : v } })
  const ids = new Set(visible.value.map((a) => a.id))
  selected.value = new Set([...selected.value].filter((id) => ids.has(id)))
}
// Select 的选项不能是空串：不筛用 all。
const groupSelect = computed({ get: () => activeGroup.value || 'all', set: (v: string) => setFilter('group', v === 'all' ? '' : v) })
const tagSelect = computed({ get: () => activeTag.value || 'all', set: (v: string) => setFilter('tag', v === 'all' ? '' : v) })
const modelSelect = computed({ get: () => activeModel.value?.id || 'all', set: (v: string) => setFilter('model', v === 'all' ? '' : v) })
// 分页（浏览器里分，每页条数记在本地）：筛选变化时回到第 1 页。
const { page, pageSize, pageItems } = usePaged(visible, 'codex2api_accounts_page_size')
watch([stateFilter, activeGroup, activeTag, () => activeModel.value?.id], () => (page.value = 1))
const emptyText = computed(() => {
  if (activeGroup.value || activeTag.value || activeModel.value) return '没有符合筛选条件的账号'
  return stateFilter.value === 'all' ? '' : `没有${stateLabels[stateFilter.value]}的账号`
})

const showAdd = ref(false)
// 添加弹窗的标签页；reauthOf 是要重新授权的账号（为 null 时弹窗是添加账号）。
const addTab = ref<'login' | 'import'>('login')
const reauthOf = ref<Account | null>(null)
function openAdd() {
  reauthOf.value = null
  showAdd.value = true
}
// 重新授权：登录同一个上游账号换上新凭据，凭据失效被停用的同时重新启用。
function reauthorize(a: Account) {
  reauthOf.value = a
  showAdd.value = true
}
// 代理列表：添加账号、分配代理、详情改绑时选。
const proxies = ref<Proxy[]>([])
const showAssign = ref(false)
// 操作栏的"检测"：检测弹窗和要检测的账号（关掉后保留，淡出动画里不变空）。
const probeOpen = ref(false)
const probeAccount = ref<Account | null>(null)
function openProbe(a: Account) {
  probeAccount.value = a
  probeOpen.value = true
}

// --- 降智检测 ---

// 检测状态：进行中时轮询，结束时汇总提示并刷新账号列表（检测失败可能冷却、停用了账号）。
const {
  state: quizState,
  job: quizJob,
  pending: quizPending,
  recentOf: quizRecent,
  any: quizAny,
  refresh: refreshQuiz,
  started: quizStarted,
} = useQuiz(onQuizFinished)
// 检测弹窗的账号（行操作是一个，选择栏是勾选的），检测记录弹窗的账号，题库弹窗。
const showQuiz = ref(false)
const quizTargets = ref<Account[]>([])
function openQuiz(list: Account[]) {
  quizTargets.value = list
  showQuiz.value = true
}
const openSelectedQuiz = () => openQuiz(accounts.value.filter((a) => selected.value.has(a.id)))
const historyOf = ref<Account | null>(null)
// 检测记录弹窗开着时，这个账号又答完一道题就重新加载。
const historyVersion = computed(() => (historyOf.value ? (quizRecent(historyOf.value.id)[0]?.id ?? 0) : 0))
function quizFromHistory(a: Account) {
  historyOf.value = null
  openQuiz([a])
}
const showBank = ref(false)
function onBankSaved(questions: QuizQuestion[]) {
  quizState.value = { ...quizState.value, questions }
}
const quizStopping = ref(false)
async function stopQuiz() {
  quizStopping.value = true
  try {
    await api.post('/api/admin/quiz/stop')
  } catch (e) {
    toastError('停止降智检测失败', e)
  } finally {
    quizStopping.value = false
  }
  await refreshQuiz()
}
// 结束时的汇总：各结果的题数（跳过是停止或账号冷却后没问的题），开始时没检测的账号按原因合计；有答错或失败的用警告样式。
function onQuizFinished(job: QuizJob) {
  const counts: [string, number][] = [['答对', job.correct], ['答错', job.wrong], ['失败', job.failed], ['跳过', job.skipped]]
  const parts = counts.filter(([, n]) => n > 0).map(([k, n]) => `${k} ${n}`)
  const lines = [parts.length ? parts.join('、') : '没有答完的题目']
  const reasons = new Map<string, number>()
  for (const s of job.skipped_accounts ?? []) reasons.set(s.reason, (reasons.get(s.reason) ?? 0) + 1)
  if (reasons.size) lines.push('未检测的账号：' + [...reasons].map(([r, n]) => `${n} 个${r}`).join('、'))
  const title = job.stopping ? '降智检测已停止' : '降智检测完成'
  const options: ExternalToast = { description: lines.join('\n'), duration: 10000, classes: { description: 'whitespace-pre-line' } }
  if (job.wrong || job.failed) toast.warning(title, options)
  else toast.success(title, options)
  load()
}
// 分组管理、批量设置分组、批量编辑标签的弹窗。
const showGroups = ref(false)
const showSetGroup = ref(false)
const showTags = ref(false)
// 额度设置：从详情、额度弹窗打开时是这一个账号，从选择栏打开时是勾选的账号。
const showQuota = ref(false)
const quotaFor = ref<Account[]>([])
function openQuota(list: Account[]) {
  quotaFor.value = list
  showQuota.value = true
}
const openSelectedQuota = () => openQuota(accounts.value.filter((a) => selected.value.has(a.id)))
// 管理标签（改名、删除）；正按改掉或删掉的标签筛选时，筛选跟着改成新名字或去掉。
const showTagManager = ref(false)
function onTagChanged(from: string, to: string) {
  if (tagFilter.value.toLowerCase() === from.toLowerCase()) setFilter('tag', to)
  load()
}
// 同步时凭据已失效或账号被上游停用（账号已被停用），提示多停留一会儿；知道是哪个账号、凭据失效时给"重新授权"按钮。
function revokedToast(e: unknown, a?: Account): ExternalToast {
  if (!(e instanceof ApiError) || (e.code !== 'invalid_key' && e.code !== 'suspended')) return {}
  if (a && e.code === 'invalid_key') return { duration: 15000, action: { label: '重新授权', onClick: () => reauthorize(a) } }
  return { duration: 15000 }
}
// 详情面板里的账号；列表刷新后换成新数据，账号被删除时关闭。点邮箱打开，邮箱悬停出下划线。
const detail = ref<Account | null>(null)
// 模型弹窗里的账号：点模型数或详情里的"全部模型"打开；列表刷新后换成新数据，账号被删除时关闭。
const modelsOf = ref<Account | null>(null)
// 额度弹窗里的账号：点额度、重置卡张数或详情里的"重置卡"打开；列表刷新后换成新数据，账号被删除时关闭。
const quotaOf = ref<Account | null>(null)
const emailLink =
  'cursor-pointer rounded-sm underline-offset-4 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring/50'
// 停用的账号：除勾选框、状态和操作外整体变淡，一眼和启用的分开。
const dimmed = (a: Account) => (a.status === 'enabled' ? undefined : 'opacity-60')


async function loadProxies() {
  try {
    proxies.value = (await api.get<{ proxies: Proxy[] }>('/api/admin/proxies')).proxies ?? []
  } catch {
    // 代理列表只在选代理时用，取不到不影响账号列表
  }
}
async function loadGroups() {
  try {
    groups.value = await fetchGroups()
  } catch {
    // 分组只在筛选、改分组时用，取不到不影响账号列表
  }
}
// clientProfiles 是可选的客户端画像和全局默认，账号详情里改画像时用。
const clientProfiles = ref<ClientProfiles>({ profiles: [], default: '' })
async function loadClientProfiles() {
  try {
    clientProfiles.value = await api.get<ClientProfiles>('/api/admin/settings/client-profiles')
  } catch {
    // 画像只在账号详情里改画像时用，取不到不影响账号列表
  }
}
async function load() {
  loadProxies()
  loadGroups()
  loadClientProfiles()
  try {
    const res = await api.get<AccountList>('/api/admin/accounts')
    accounts.value = res.accounts ?? []
    concurrencyDefaults.value = res.concurrency_defaults
    lowQuota.value = res.low_quota ?? 0
    quotaRefresh.value = res.quota_refresh ?? 0
    resetCreditAuto.value = !!res.reset_credit_auto
    loadError.value = ''
    // 已经不存在的账号（被删除）从勾选里去掉。
    const ids = new Set(accounts.value.map((a) => a.id))
    selected.value = new Set([...selected.value].filter((id) => ids.has(id)))
    if (detail.value) detail.value = accounts.value.find((a) => a.id === detail.value?.id) ?? null
    if (modelsOf.value) modelsOf.value = accounts.value.find((a) => a.id === modelsOf.value?.id) ?? null
    if (quotaOf.value) quotaOf.value = accounts.value.find((a) => a.id === quotaOf.value?.id) ?? null
    if (historyOf.value) historyOf.value = accounts.value.find((a) => a.id === historyOf.value?.id) ?? null
  } catch (e) {
    loadError.value = errorMessage(e)
  }
}
onMounted(load)

// act 执行单个账号的操作：失败时 Toast 提示（标题带上账号），成功的启停、删除看列表变化即可。
// 失败后也刷新列表：同步遇到凭据失效、账号被上游停用时后端已停用账号。
async function act(a: Account, what: string, fn: () => Promise<unknown>) {
  busy.value = a.id
  try {
    await fn()
  } catch (e) {
    toastError(`${what}失败：${accountLabel(a)}`, e, revokedToast(e, a))
  } finally {
    busy.value = null
  }
  await load()
}

interface SyncResult {
  account: Account
}
// 同步成功也提示一下：同步不一定改变列表上看得见的内容。
async function sync(id: number) {
  const a = accounts.value.find((x) => x.id === id)
  if (!a) return
  await act(a, '同步', async () => {
    const res = await api.post<SyncResult>(`/api/admin/accounts/${id}/sync`)
    toast.success(`已同步 ${accountLabel(res.account)}`, { description: `${modelCount(res.account.models)} 个模型` })
  })
}
const toggle = (a: Account) =>
  act(a, a.status === 'enabled' ? '停用' : '启用', () =>
    api.post(`/api/admin/accounts/${a.id}/${a.status === 'enabled' ? 'disable' : 'enable'}`),
  )
async function remove(a: Account) {
  const ok = await confirm({
    title: `删除账号 ${accountLabel(a)}？`,
    description: '删除后号池不再使用它，调用记录保留。要恢复需要重新添加。',
    confirmText: '删除',
    destructive: true,
  })
  if (ok) act(a, '删除', () => api.del(`/api/admin/accounts/${a.id}`))
}

// --- 检测被上游停用的账号是否恢复（上游的停用可能是临时的） ---

// 被上游停用的账号（原因带 suspended，和状态徽章的"已封禁"一致）；有这样的账号时顶栏才出"检测封禁"。
const banned = computed(() => accounts.value.filter((a) => a.status !== 'enabled' && a.disabled_reason?.includes('suspended')))
const rechecking = ref(false)
async function recheckBanned() {
  const n = banned.value.length
  const ok = await confirm({
    title: `检测 ${n} 个被封禁的账号是否恢复？`,
    description: '每个账号用模型目录里的第一个模型发一条 "Hi"，会记进用量、消耗少量额度；能正常调用的自动启用。',
    confirmText: '检测',
  })
  if (!ok) return
  rechecking.value = true
  try {
    const { results } = await api.post<{ results: RecheckResult[] }>('/api/admin/accounts/recheck-banned')
    const unbanned = results.filter((r) => r.result === 'unbanned').length
    const still = results.filter((r) => r.result === 'banned').length
    const failed = results.filter((r) => r.result === 'failed')
    const parts = [unbanned && `${unbanned} 个已恢复并启用`, still && `${still} 个仍被封禁`, failed.length && `${failed.length} 个没检测成`].filter(Boolean)
    // 没检测成的逐个列出原因（最多 5 个），同批量同步
    const label = (r: RecheckResult) => {
      const a = accounts.value.find((x) => x.id === r.id)
      return a ? accountLabel(a) : r.email || `#${r.id}`
    }
    const lines = failed.slice(0, 5).map((r) => `${label(r)}：${r.message || r.kind || '未知原因'}`)
    if (failed.length > 5) lines.push(`另有 ${failed.length - 5} 个没检测成`)
    const options: ExternalToast = failed.length ? { description: lines.join('\n'), duration: 12000, classes: { description: 'whitespace-pre-line' } } : {}
    const title = `检测封禁账号：${parts.join('，') || '没有被封禁的账号'}`
    if (failed.length) toast.warning(title, options)
    else if (unbanned) toast.success(title)
    else toast.info(title)
    await load()
  } catch (e) {
    toastError('检测封禁账号失败', e)
  } finally {
    rechecking.value = false
  }
}

// --- 批量操作 ---

// 勾选的账号 ID；表头勾选框部分勾选时显示为横杠。
const selected = ref(new Set<number>())
// 表头勾选框和"全选"只管当前这一页（shadcn 数据表格的做法），翻页后已勾的保留，批量操作作用于所有勾选的账号。
const allChecked = computed<boolean | 'indeterminate'>(() => {
  const n = pageItems.value.filter((a) => selected.value.has(a.id)).length
  if (!n) return false
  return n === pageItems.value.length ? true : 'indeterminate'
})
function checkAll(on: boolean | 'indeterminate') {
  const next = new Set(selected.value)
  for (const a of pageItems.value) {
    if (on === true) next.add(a.id)
    else next.delete(a.id)
  }
  selected.value = next
}
function check(id: number, on: boolean | 'indeterminate') {
  const next = new Set(selected.value)
  if (on === true) next.add(id)
  else next.delete(id)
  selected.value = next
}
const clearSelection = () => (selected.value = new Set())

// batchBusy 是正在进行的批量操作，syncProgress 是批量同步的进度（如 "2/5"）。
const batchBusy = ref<'' | 'enable' | 'disable' | 'delete' | 'sync'>('')
const syncProgress = ref('')
async function batch(action: 'enable' | 'disable' | 'delete') {
  const ids = [...selected.value]
  if (action === 'delete') {
    const ok = await confirm({
      title: `删除选中的 ${ids.length} 个账号？`,
      description: '删除后号池不再使用它们，调用记录保留。要恢复需要重新添加。',
      confirmText: '删除',
      destructive: true,
    })
    if (!ok) return
  }
  batchBusy.value = action
  try {
    await api.post('/api/admin/accounts/batch', { action, ids })
    if (action === 'delete') clearSelection()
  } catch (e) {
    toastError(`批量${batchLabels[action]}失败`, e)
  } finally {
    batchBusy.value = ''
  }
  await load()
}
const batchLabels = { enable: '启用', disable: '停用', delete: '删除' } as const

// 批量同步要请求上游：逐个同步，间隔 2 秒，结束后给一条汇总提示。
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))
async function batchSync() {
  const list = accounts.value.filter((a) => selected.value.has(a.id))
  const failed: { email: string; error: unknown }[] = []
  batchBusy.value = 'sync'
  try {
    for (const [i, a] of list.entries()) {
      if (i > 0) await sleep(2000)
      syncProgress.value = `${i + 1}/${list.length}`
      busy.value = a.id
      try {
        await api.post(`/api/admin/accounts/${a.id}/sync`)
      } catch (e) {
        if (isUnauthorized(e)) return
        failed.push({ email: accountLabel(a), error: e })
      }
    }
  } finally {
    busy.value = null
    batchBusy.value = ''
    syncProgress.value = ''
  }
  await load()
  toastBatchSync(list.length, failed)
}
// 汇总提示：全部成功只报数量；有失败的逐个列出原因（最多 5 个），有凭据失效或账号停用的提示多停留一会儿。
function toastBatchSync(total: number, failed: { email: string; error: unknown }[]) {
  if (!failed.length) {
    toast.success(`已同步 ${total} 个账号`)
    return
  }
  const lines = failed.slice(0, 5).map((f) => `${f.email}：${(f.error as Error).message}`)
  if (failed.length > 5) lines.push(`另有 ${failed.length - 5} 个失败`)
  const revoked = failed.find((f) => f.error instanceof ApiError && (f.error.code === 'invalid_key' || f.error.code === 'suspended'))
  const options: ExternalToast = {
    description: lines.join('\n'),
    duration: 12000,
    classes: { description: 'whitespace-pre-line' },
    ...(revoked ? revokedToast(revoked.error) : {}),
  }
  if (failed.length === total) toast.error(`${total} 个账号同步失败`, options)
  else toast.warning(`同步完成：成功 ${total - failed.length} 个，失败 ${failed.length} 个`, options)
}
</script>

<template>
  <div class="space-y-6">
    <PageActions>
      <!-- 降智检测进行中：进度按钮，点开可以停止 -->
      <QuizProgress v-if="running(quizJob)" :job="quizJob" :stopping="quizStopping" @stop="stopQuiz" />
      <!-- 显示列只对表格有用：和表格同一个容器查询，卡片布局时不显示 -->
      <div class="hidden @min-[68rem]/main:block"><ColumnSettings v-model="columns" :defs="columnDefs" /></div>
      <!-- 检测封禁：只在有被封禁的账号时出现，手机上只显示图标 -->
      <Button v-if="banned.length" variant="outline" size="sm" class="max-sm:px-2" :disabled="rechecking" @click="recheckBanned">
        <RefreshCw v-if="rechecking" class="animate-spin" /><ShieldCheck v-else /><span class="max-sm:sr-only">检测封禁</span>
      </Button>
      <!-- 分组、标签：手机上顶栏放不下，只显示图标 -->
      <Button variant="outline" size="sm" class="max-sm:px-2" @click="showGroups = true"><Folders /><span class="max-sm:sr-only">分组</span></Button>
      <Button variant="outline" size="sm" class="max-sm:px-2" @click="showTagManager = true"><Tags /><span class="max-sm:sr-only">标签</span></Button>
      <!-- 降智检测进行中顶栏多了进度按钮，手机上添加账号只显示图标 -->
      <Button size="sm" :class="running(quizJob) && 'max-sm:px-2'" @click="openAdd"><Plus /><span :class="running(quizJob) && 'max-sm:sr-only'">添加账号</span></Button>
    </PageActions>

    <LoadError v-if="loadError" :message="loadError" />
    <PoolPauseAlert v-if="live.poolPause.value" :pause="live.poolPause.value" @resumed="live.refresh()" />

    <!-- 筛选：状态；有分组、标签、模型目录时再加分组、标签、模型下拉框 -->
    <div v-if="accounts.length" class="flex flex-wrap items-center gap-x-4 gap-y-2">
      <SegmentedControl :model-value="stateFilter" :options="stateOptions" label="状态" @update:model-value="(v) => setFilter('state', v)" />
      <div v-if="groups.length" class="flex items-center gap-2">
        <span class="text-sm text-muted-foreground" aria-hidden="true">分组</span>
        <Select v-model="groupSelect">
          <SelectTrigger size="sm" class="min-w-24" aria-label="分组"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部</SelectItem>
            <SelectItem value="none">未分组</SelectItem>
            <SelectSeparator />
            <SelectItem v-for="g in groups" :key="g.id" :value="String(g.id)">{{ g.name }}</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <div v-if="tags.length" class="flex items-center gap-2">
        <span class="text-sm text-muted-foreground" aria-hidden="true">标签</span>
        <Select v-model="tagSelect">
          <SelectTrigger size="sm" class="min-w-24" aria-label="标签"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部</SelectItem>
            <SelectSeparator />
            <SelectItem v-for="t in tags" :key="t" :value="t">{{ t }}</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <!-- 模型：选项右边是能用它的账号数 -->
      <div v-if="models.length" class="flex items-center gap-2">
        <span class="text-sm text-muted-foreground" aria-hidden="true">模型</span>
        <Select v-model="modelSelect">
          <SelectTrigger size="sm" class="min-w-24" aria-label="模型">
            <SelectValue>{{ activeModel?.label ?? '全部' }}</SelectValue>
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部</SelectItem>
            <SelectSeparator />
            <SelectItem v-for="m in usableModels" :key="m.id" :value="m.id" class="*:[span]:last:flex-1">
              {{ m.label }}<span class="ml-auto pl-2 text-muted-foreground tabular-nums">{{ m.total }}</span>
            </SelectItem>
            <template v-if="disabledOnlyModels.length">
              <SelectSeparator />
              <SelectGroup class="p-0">
                <SelectLabel>只有停用的账号有</SelectLabel>
                <SelectItem v-for="m in disabledOnlyModels" :key="m.id" :value="m.id" class="*:[span]:last:flex-1">
                  {{ m.label }}<span class="ml-auto pl-2 text-muted-foreground tabular-nums">{{ m.total }}</span>
                </SelectItem>
              </SelectGroup>
            </template>
          </SelectContent>
        </Select>
      </div>
    </div>

    <!-- 内容区放不下默认列时：卡片列表。按内容区宽度（容器查询）切换，侧边栏收起展开都准；
         默认列实测约需 67rem，阈值 68rem（改默认列时重新量） -->
    <div v-if="showList" class="divide-y overflow-hidden rounded-lg border @min-[68rem]/main:hidden">
      <div v-for="a in pageItems" :key="a.id" :class="['flex items-start gap-3 p-4', selected.has(a.id) && 'bg-muted/50']">
        <Checkbox
          :model-value="selected.has(a.id)"
          :aria-label="`选择 ${accountLabel(a)}`"
          class="mt-0.5"
          @update:model-value="(v) => check(a.id, v)"
        />
        <div class="min-w-0 flex-1 space-y-1.5">
          <div :class="['flex min-w-0 items-center gap-2', dimmed(a)]">
            <button type="button" :class="['min-w-0 truncate text-left text-sm', emailLink]" @click="detail = a">{{ accountLabel(a) }}</button>
            <PlanBadge :plan="a.plan" :checked-at="a.quota_refreshed_at" :expires-at="a.plan_expires_at" compact />
          </div>
          <!-- 停用的账号：状态徽章提到标签前面（邮箱那行放不下），其余内容变淡 -->
          <div class="flex min-w-0 flex-wrap items-center gap-2">
            <StatusBadge v-if="a.status !== 'enabled'" :enabled="false" :reason="a.disabled_reason" />
            <AccountTagsPicker :account="a" :suggestions="tags" :class="dimmed(a)" @changed="load" />
          </div>
          <div :class="['flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground', dimmed(a)]">
            <StatusBadge v-if="a.status === 'enabled'" :enabled="true" />
            <WarmupBadge v-if="warmupOf(a)" :state="warmupOf(a)!" />
            <CooldownBadge :account="a" />
            <QuotaCapBadge :account="a" />
            <PlanExhaustedBadge :account="a" />
            <PlanExpiryBadge :account="a" />
            <span class="inline-flex min-w-0 items-center gap-0.5"><span v-if="a.group_id" class="shrink-0">分组</span><AccountGroupPicker :account="a" :groups="groups" @changed="load" /></span>
            <button v-if="a.models?.length" type="button" :class="emailLink" @click="modelsOf = a">{{ modelCount(a.models) }} 个模型</button>
            <span v-else>0 个模型</span>
            <button v-if="a.reset_credits" type="button" :class="emailLink" @click="quotaOf = a">重置卡 {{ a.reset_credits }}</button>
            <span class="inline-flex items-center gap-0.5">
              <span class="shrink-0">并发</span>
              <AccountConcurrencyPicker
                :account="a"
                :in-flight="inFlightOf(a)"
                :limit="limitOf(a)"
                :default-concurrency="defaultFor(a)"
                :follow="followOf(a)"
                :warmup="warmupOf(a)"
                @changed="load"
              >
                <span :class="inFlightOf(a) ? 'text-foreground' : undefined">{{ inFlightOf(a) }}</span>
                &nbsp;/&nbsp;{{ warmupOf(a) ? limitOf(a) : a.max_concurrency || `${defaultFor(a)}（默认）` }}
              </AccountConcurrencyPicker>
            </span>
            <span>{{ a.synced_at ? `同步于 ${fmtAgo(a.synced_at)}` : '未同步' }}</span>
            <span class="inline-flex min-w-0 items-center gap-0.5"><span class="shrink-0">代理</span><AccountProxyPicker :account="a" :proxies="proxies" @changed="load" /></span>
          </div>
          <div :class="dimmed(a)">
            <QuotaSummary :account="a" :low-quota="lowQuota" :quota-refresh="quotaRefresh" row clickable @open="quotaOf = a" />
          </div>
          <div v-if="quizRecent(a.id).length || quizPending.has(a.id)" :class="['flex items-center gap-2 text-xs text-muted-foreground', dimmed(a)]">
            <span>降智检测</span>
            <QuizStrip :results="quizRecent(a.id)" :pending="quizPending.get(a.id)" @open="historyOf = a" />
          </div>
          <!-- 手机上没有悬停，停用原因直接显示（不变淡） -->
          <div v-if="a.status !== 'enabled' && a.disabled_reason" class="text-xs text-muted-foreground">停用原因：{{ a.disabled_reason }}</div>
        </div>
        <div class="-mr-1 flex shrink-0">
          <IconAction label="详情" @click="detail = a"><FileText /></IconAction>
          <IconAction label="同步" :disabled="busy === a.id" @click="sync(a.id)">
            <RefreshCw :class="busy === a.id ? 'animate-spin' : ''" />
          </IconAction>
          <IconAction :label="a.status === 'enabled' ? '停用' : '启用'" :tone="a.status === 'enabled' ? 'warning' : 'default'" :disabled="busy === a.id" @click="toggle(a)">
            <PowerOff v-if="a.status === 'enabled'" /><Power v-else />
          </IconAction>
          <IconAction label="删除" tone="danger" :disabled="busy === a.id" @click="remove(a)">
            <Trash2 />
          </IconAction>
        </div>
      </div>
      <p v-if="!accounts.length" class="px-4 py-10 text-center text-sm text-muted-foreground">还没有账号，点击上方"添加账号"。</p>
      <p v-else-if="!visible.length" class="px-4 py-10 text-center text-sm text-muted-foreground">{{ emptyText }}</p>
    </div>

    <!-- 内容区放得下默认列时：表格。列可在"显示列"里设置，开得多放不下时横向滚动，操作列固定在最右 -->
    <div v-if="showList" class="hidden overflow-x-auto rounded-lg border @min-[68rem]/main:block">
      <Table>
        <TableHeader>
          <TableRow>
            <!-- 勾选列（shadcn 数据表格的做法）：表头全选，部分勾选时显示横杠 -->
            <TableHead class="w-px pr-0 pl-4">
              <Checkbox
                :model-value="allChecked"
                aria-label="全选"
                :disabled="!visible.length"
                class="data-[state=indeterminate]:border-primary data-[state=indeterminate]:bg-primary data-[state=indeterminate]:text-primary-foreground dark:data-[state=indeterminate]:bg-primary"
                @update:model-value="checkAll"
              >
                <Minus v-if="allChecked === 'indeterminate'" /><Check v-else />
              </Checkbox>
            </TableHead>
            <TableHead class="w-full">账号</TableHead>
            <template v-for="key in shownColumns" :key="key">
              <TableHead v-if="key === 'name'">名称</TableHead>
              <TableHead v-else-if="key === 'hint'">标识</TableHead>
              <TableHead v-else-if="key === 'group'" class="text-center">分组</TableHead>
              <TableHead v-else-if="key === 'quota'" class="text-center">额度</TableHead>
              <TableHead v-else-if="key === 'quiz'" class="text-center whitespace-nowrap">降智检测</TableHead>
              <TableHead v-else-if="key === 'models'" class="text-center">模型</TableHead>
              <TableHead v-else-if="key === 'concurrency'" class="text-center">并发</TableHead>
              <TableHead v-else-if="key === 'status'" class="text-center">状态</TableHead>
              <TableHead v-else-if="key === 'proxy'" class="text-center">代理</TableHead>
              <TableHead v-else-if="key === 'synced'" class="text-center">最近同步</TableHead>
            </template>
            <TableHead :class="['px-4 text-center', stickyActionHead]">操作</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <TableRow v-for="a in pageItems" :key="a.id" class="group" :data-state="selected.has(a.id) ? 'selected' : undefined">
            <TableCell class="pr-0 pl-4">
              <Checkbox :model-value="selected.has(a.id)" :aria-label="`选择 ${accountLabel(a)}`" @update:model-value="(v) => check(a.id, v)" />
            </TableCell>
            <!-- 账号：邮箱和套餐胶囊，下面是标签（点击修改）。停用的账号除勾选框、状态和操作外的单元格都变淡 -->
            <TableCell class="py-1.5" :class="dimmed(a)">
              <div class="flex items-center gap-2">
                <button type="button" :class="['text-left', emailLink]" @click="detail = a">{{ accountLabel(a) }}</button>
                <PlanBadge :plan="a.plan" :checked-at="a.quota_refreshed_at" :expires-at="a.plan_expires_at" compact />
              </div>
              <AccountTagsPicker :account="a" :suggestions="tags" class="mt-1" @changed="load" />
            </TableCell>
            <template v-for="key in shownColumns" :key="key">
              <TableCell v-if="key === 'name'" class="text-muted-foreground" :class="dimmed(a)">{{ a.name || '—' }}</TableCell>
              <TableCell v-else-if="key === 'hint'" class="font-mono text-xs whitespace-nowrap text-muted-foreground" :class="dimmed(a)">{{ a.hint || '—' }}</TableCell>
              <!-- 分组：点击修改 -->
              <TableCell v-else-if="key === 'group'" class="max-w-40 text-center" :class="dimmed(a)">
                <AccountGroupPicker :account="a" :groups="groups" @changed="load" />
              </TableCell>
              <!-- 额度：最紧的窗口，点击打开额度弹窗（各窗口、重置卡） -->
              <TableCell v-else-if="key === 'quota'" class="py-1.5" :class="dimmed(a)">
                <div class="flex justify-center">
                  <QuotaSummary :account="a" :low-quota="lowQuota" :quota-refresh="quotaRefresh" clickable @open="quotaOf = a" />
                </div>
              </TableCell>
              <!-- 降智检测：最近 10 次答题，点击打开检测记录 -->
              <TableCell v-else-if="key === 'quiz'" class="text-center" :class="dimmed(a)">
                <!-- 套一层 flex：答题条是 inline-flex，直接放在单元格里会落在文字基线上、比别的列偏上 -->
                <div v-if="quizRecent(a.id).length || quizPending.has(a.id)" class="flex justify-center">
                  <QuizStrip :results="quizRecent(a.id)" :pending="quizPending.get(a.id)" @open="historyOf = a" />
                </div>
                <span v-else class="text-muted-foreground">—</span>
              </TableCell>
              <!-- 模型：点数字打开模型弹窗；没有模型目录（没同步过）时不能点 -->
              <TableCell v-else-if="key === 'models'" class="text-center tabular-nums" :class="dimmed(a)">
                <button v-if="a.models?.length" type="button" :class="emailLink" title="查看能用的模型" @click="modelsOf = a">{{ modelCount(a.models) }}</button>
                <span v-else class="text-muted-foreground">0</span>
              </TableCell>
              <!-- 并发：当前进行中 / 生效中的上限（新号预热中是压低后的上限）；当前为 0 时灰色，上限始终灰色。点击修改上限，
                   面板里写出现状（预热中的正常上限、跟随全局） -->
              <TableCell v-else-if="key === 'concurrency'" class="text-center" :class="dimmed(a)">
                <AccountConcurrencyPicker
                  :account="a"
                  :in-flight="inFlightOf(a)"
                  :limit="limitOf(a)"
                  :default-concurrency="defaultFor(a)"
                  :follow="followOf(a)"
                  :warmup="warmupOf(a)"
                  @changed="load"
                />
              </TableCell>
              <!-- 状态：启用/停用，预热中、冷却中时附加徽章。多个徽章竖着叠放（额度列本来就是两行），不把表格撑宽 -->
              <TableCell v-else-if="key === 'status'">
                <div class="flex flex-col items-center gap-1">
                  <StatusBadge :enabled="a.status === 'enabled'" :reason="a.disabled_reason" />
                  <WarmupBadge v-if="warmupOf(a)" :state="warmupOf(a)!" />
                  <CooldownBadge :account="a" />
                  <QuotaCapBadge :account="a" />
                  <PlanExhaustedBadge :account="a" />
                  <PlanExpiryBadge :account="a" />
                </div>
              </TableCell>
              <!-- 代理：点击改绑 -->
              <TableCell v-else-if="key === 'proxy'" class="text-center" :class="dimmed(a)"><AccountProxyPicker :account="a" :proxies="proxies" @changed="load" /></TableCell>
              <TableCell v-else-if="key === 'synced'" class="text-center text-muted-foreground" :class="dimmed(a)">{{ fmtAgo(a.synced_at) }}</TableCell>
            </template>
            <TableCell :class="['px-4', stickyActionCell]">
              <div class="flex justify-center gap-0.5">
                <IconAction label="详情" @click="detail = a"><FileText /></IconAction>
                <IconAction label="检测" @click="openProbe(a)"><Stethoscope /></IconAction>
                <IconAction label="降智检测" @click="openQuiz([a])"><Brain /></IconAction>
                <IconAction label="同步" :disabled="busy === a.id" @click="sync(a.id)">
                  <RefreshCw :class="busy === a.id ? 'animate-spin' : ''" />
                </IconAction>
                <IconAction :label="a.status === 'enabled' ? '停用' : '启用'" :tone="a.status === 'enabled' ? 'warning' : 'default'" :disabled="busy === a.id" @click="toggle(a)">
                  <PowerOff v-if="a.status === 'enabled'" /><Power v-else />
                </IconAction>
                <IconAction label="删除" tone="danger" :disabled="busy === a.id" @click="remove(a)">
                  <Trash2 />
                </IconAction>
              </div>
            </TableCell>
          </TableRow>
          <!-- 勾选框、账号、操作三列固定，加上显示的可选列 -->
          <TableEmpty v-if="!accounts.length" :colspan="shownColumns.length + 3">还没有账号，点击右上角"添加账号"。</TableEmpty>
          <TableEmpty v-else-if="!visible.length" :colspan="shownColumns.length + 3">{{ emptyText }}</TableEmpty>
        </TableBody>
      </Table>
    </div>

    <TablePagination v-if="showList && accounts.length" v-model:page="page" v-model:page-size="pageSize" :total="visible.length" unit="个" />

    <!-- 有勾选时顶栏换成选择栏。卡片列表没有表头勾选框，"全选"只在卡片布局显示（顶栏也是 @container/main，同一个切换点）；
         手机上操作按钮只显示图标（文字留给读屏），一行放得下 -->
    <SelectionBar :count="selected.size" @clear="clearSelection">
      <Button v-if="allChecked !== true" variant="ghost" size="sm" class="@min-[68rem]/main:hidden" :disabled="!!batchBusy" @click="checkAll(true)">
        全选
      </Button>
      <Button variant="ghost" size="sm" class="max-sm:px-2" :disabled="!!batchBusy" @click="batch('enable')">
        <Power /><span class="max-sm:sr-only">启用</span>
      </Button>
      <Button variant="ghost" size="sm" class="max-sm:px-2" :disabled="!!batchBusy" @click="batch('disable')">
        <PowerOff /><span class="max-sm:sr-only">停用</span>
      </Button>
      <Button variant="ghost" size="sm" class="max-sm:px-2" :disabled="!!batchBusy" @click="batchSync">
        <RefreshCw :class="batchBusy === 'sync' && 'animate-spin'" />
        <span v-if="batchBusy === 'sync'" class="tabular-nums"><span class="max-sm:hidden">同步中 </span>{{ syncProgress }}</span>
        <span v-else class="max-sm:sr-only">同步</span>
      </Button>
      <!-- 分配代理、设置分组、编辑标签：手机上一行放不下，收进"更多"菜单 -->
      <Button variant="ghost" size="sm" class="max-sm:hidden" :disabled="!!batchBusy" @click="showAssign = true"><Network />分配代理</Button>
      <Button variant="ghost" size="sm" class="max-sm:hidden" :disabled="!!batchBusy" @click="showSetGroup = true"><FolderInput />设置分组</Button>
      <Button variant="ghost" size="sm" class="max-sm:hidden" :disabled="!!batchBusy" @click="showTags = true"><Tag />编辑标签</Button>
      <Button variant="ghost" size="sm" class="max-sm:hidden" :disabled="!!batchBusy" @click="openSelectedQuota"><Gauge />额度设置</Button>
      <Button variant="ghost" size="sm" class="max-sm:hidden" :disabled="!!batchBusy" @click="openSelectedQuiz"><Brain />降智检测</Button>
      <DropdownMenu>
        <DropdownMenuTrigger as-child>
          <Button variant="ghost" size="sm" class="px-2 sm:hidden" :disabled="!!batchBusy"><Ellipsis /><span class="sr-only">更多</span></Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" class="min-w-36">
          <DropdownMenuItem @select="showAssign = true"><Network />分配代理</DropdownMenuItem>
          <DropdownMenuItem @select="showSetGroup = true"><FolderInput />设置分组</DropdownMenuItem>
          <DropdownMenuItem @select="showTags = true"><Tag />编辑标签</DropdownMenuItem>
          <DropdownMenuItem @select="openSelectedQuota"><Gauge />额度设置</DropdownMenuItem>
          <DropdownMenuItem @select="openSelectedQuiz"><Brain />降智检测</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <Button
        variant="ghost"
        size="sm"
        class="text-destructive hover:bg-destructive/10 hover:text-destructive max-sm:px-2"
        :disabled="!!batchBusy"
        @click="batch('delete')"
      >
        <Trash2 /><span class="max-sm:sr-only">删除</span>
      </Button>
    </SelectionBar>

    <AddAccountDialog v-model:open="showAdd" v-model:tab="addTab" :proxies="proxies" :reauth="reauthOf" @added="load" />
    <AssignProxyDialog v-model:open="showAssign" :ids="[...selected]" :proxies="proxies" @done="load" />
    <ProbeDialog v-if="probeAccount" v-model:open="probeOpen" :account="probeAccount" @changed="load" />
    <GroupsDialog v-model:open="showGroups" :groups="groups" @changed="load" />
    <TagsDialog
      v-model:open="showTagManager"
      :accounts="accounts"
      @renamed="onTagChanged"
      @removed="(tag) => onTagChanged(tag, '')"
      @filter="(tag) => setFilter('tag', tag)"
    />
    <SetGroupDialog v-model:open="showSetGroup" :ids="[...selected]" :groups="groups" @done="load" @manage="showGroups = true" />
    <BatchTagsDialog v-model:open="showTags" :ids="[...selected]" :accounts="accounts" @done="load" />
    <AccountSheet
      v-model:account="detail"
      :low-quota="lowQuota"
      :quota-refresh="quotaRefresh"
      :default-concurrency="detail ? defaultFor(detail) : 0"
      :follow="detail ? followOf(detail) : ''"
      :in-flight="detail ? inFlightOf(detail) : 0"
      :warmup="detail ? warmupOf(detail) : undefined"
      :syncing="!!detail && busy === detail.id"
      :proxies="proxies"
      :groups="groups"
      :tag-suggestions="tags"
      :client-profiles="clientProfiles"
      @sync="sync"
      @changed="load"
      @models="modelsOf = detail"
      @quota="detail && openQuota([detail])"
      @credits="quotaOf = detail"
      @reauthorize="detail && reauthorize(detail)"
    />
    <AccountModelsDialog v-model:account="modelsOf" />
    <AccountQuotaDialog
      v-model:account="quotaOf"
      :low-quota="lowQuota"
      :quota-refresh="quotaRefresh"
      :reset-credit-auto="resetCreditAuto"
      @changed="load"
      @settings="quotaOf && openQuota([quotaOf])"
    />
    <QuotaSettingsDialog v-model:open="showQuota" :accounts="quotaFor" @done="load" />
    <QuizDialog
      v-model:open="showQuiz"
      :accounts="quizTargets"
      :questions="quizState.questions"
      :busy="running(quizJob)"
      @started="quizStarted"
      @bank="showBank = true"
    />
    <QuizHistoryDialog v-model:account="historyOf" :version="historyVersion" @quiz="quizFromHistory" @cleared="refreshQuiz" />
    <QuizBankDialog v-model:open="showBank" :questions="quizState.questions" @saved="onBankSaved" />
  </div>
</template>
