<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import {
  api,
  errorMessage,
  type ClientProfiles,
  type PlanInfo,
  type ResetWindow,
  type Scheduling,
  type SchedulingResponse,
  type StickyMode,
  type Strategy,
} from '@/api/client'
import { Switch } from '@/components/ui/switch'
import SegmentedControl from '@/components/SegmentedControl.vue'
import SettingGrid from './SettingGrid.vue'
import SettingCard from './SettingCard.vue'
import SettingRow from './SettingRow.vue'
import UnitInput from './UnitInput.vue'
import UnsavedBar from './UnsavedBar.vue'
import { toastError } from '@/lib/toast'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import SuggestTagsInput from '@/components/SuggestTagsInput.vue'
import TimezoneCombobox from '@/components/TimezoneCombobox.vue'
import { ChevronDown } from '@lucide/vue'
import { cn } from '@/lib/utils'

// 表单按界面上的单位存：额度刷新间隔、会话粘性的闲置失效以分钟显示，其余以秒；接口除建连等待用毫秒外都用秒。
// 额度刷新间隔 0 表示关闭，表单拆成开关和分钟数，关闭时分钟数保留默认的 15。
// 按套餐的并发上限：表单里每个套餐都有值（没改过的是套餐的默认值），保存时只发和默认值不同的。
interface Form {
  concPlans: Record<string, number>
  concOther: number
  slotWait: number
  maxAttempts: number
  cooldownWait: number
  rlBase: number
  rlMax: number
  serverError: number
  quotaOn: boolean
  quotaEvery: number
  lowQuota: number
  idleOn: boolean
  idleSecs: number
  upstreamWs: boolean
  wsWait: number
  wsIdle: number
  requireProxy: boolean
  strategy: Strategy
  resetWindow: ResetWindow
  resetTolerance: number
  stickyMode: StickyMode
  stickyMin: number
  tosPause: boolean
  tosHours: number
  keyQueue: number
  keyQueueWait: number
  // 定时开窗：openTz 是按哪个时区算，改了开窗的设置时换成浏览器的时区（见 touchOpen）。
  openOn: boolean
  openCron: string[]
  openModel: string
  openTz: string
  tzRewrite: boolean
  tzDefault: string
  stripGit: boolean
  // 自动使用重置卡：开关、长周期额度剩余阈值（%）、到期前多少分钟用（0 为不按到期用）。
  resetAuto: boolean
  resetMaxRemaining: number
  resetLead: number
  rerouteHours: number
  connectRetries: number
  repairReasoning: boolean
}
const MIN = 60
// browserTz 是浏览器的时区，定时开窗保存时用它。
const browserTz = Intl.DateTimeFormat().resolvedOptions().timeZone
const MS = 1000
const QUOTA_DEFAULT_MIN = 15
const IDLE_DEFAULT_SECS = 300

// 选号方式、会话粘性的选项和各自的一行说明。
const strategyOptions: { value: Strategy; label: string }[] = [
  { value: 'round_robin', label: '轮询' },
  { value: 'smart', label: '智能' },
  { value: 'reset_first', label: '重置优先' },
]
const strategyHints: Record<Strategy, string> = {
  round_robin: '能用的账号轮流用',
  smart: '按负载、额度、失败率和延迟打分',
  reset_first: '先用额度最快重置的账号',
}
const resetWindowOptions: { value: ResetWindow; label: string }[] = [
  { value: 'long', label: '长周期' },
  { value: 'short', label: '短周期' },
]
const resetWindowHints: Record<ResetWindow, string> = {
  long: '比较每周、每月额度的重置时间',
  short: '比较 5 小时额度的重置时间',
}
const stickyOptions: { value: StickyMode; label: string }[] = [
  { value: 'off', label: '关闭' },
  { value: 'preferred', label: '优先' },
  { value: 'strict', label: '严格' },
]
const stickyHints: Record<StickyMode, string> = {
  off: '每个请求按选号方式选',
  preferred: '原账号暂时接不了时临时借号',
  strict: '原账号并发满时先等它，再借号',
}

// plans 是上游适配列出的套餐（GET 设置时一起返回）。
const plans = ref<PlanInfo[]>([])
// 并发卡片默认只列号池里有账号的套餐和改过默认值的，点"全部套餐"展开其余的；号池里没有认得出套餐的账号时全部列出。
const allPlans = ref(false)
const anyPlanUsed = computed(() => plans.value.some((p) => p.accounts > 0))
const shownPlans = computed(() =>
  allPlans.value || !anyPlanUsed.value
    ? plans.value
    : plans.value.filter((p) => p.accounts > 0 || (!!form.value && form.value.concPlans[p.id] !== p.concurrency)),
)
function planHint(p: PlanInfo): string {
  return p.accounts > 0 ? `${p.group} · ${p.accounts} 个号` : p.group
}

function toForm(s: Scheduling): Form {
  return {
    concPlans: Object.fromEntries(plans.value.map((p) => [p.id, s.concurrency_plans[p.id] ?? p.concurrency])),
    concOther: s.concurrency,
    slotWait: s.slot_wait,
    maxAttempts: s.max_attempts,
    cooldownWait: s.cooldown_wait,
    rlBase: s.rate_limit_base,
    rlMax: s.rate_limit_max,
    serverError: s.server_error_cooldown,
    quotaOn: s.quota_refresh > 0,
    quotaEvery: s.quota_refresh > 0 ? s.quota_refresh / MIN : QUOTA_DEFAULT_MIN,
    lowQuota: s.low_quota,
    idleOn: s.stream_idle > 0,
    idleSecs: s.stream_idle > 0 ? s.stream_idle : IDLE_DEFAULT_SECS,
    upstreamWs: s.upstream_websocket,
    wsWait: s.upstream_websocket_wait_ms / MS,
    wsIdle: s.upstream_websocket_idle,
    requireProxy: s.require_proxy,
    strategy: s.strategy,
    resetWindow: s.reset_window,
    resetTolerance: s.reset_tolerance_minutes,
    stickyMode: s.sticky_mode,
    stickyMin: s.sticky_ttl / MIN,
    tosPause: s.tos_pause,
    tosHours: s.tos_pause_hours,
    keyQueue: s.key_queue,
    keyQueueWait: s.key_queue_wait,
    openOn: s.window_open_enabled,
    openCron: [...s.window_open_cron],
    openModel: s.window_open_model,
    openTz: s.window_open_timezone,
    tzRewrite: s.timezone_rewrite,
    tzDefault: s.timezone_default,
    stripGit: s.strip_workspace_git,
    resetAuto: s.reset_credit_auto,
    resetMaxRemaining: s.reset_credit_max_remaining,
    resetLead: s.reset_credit_lead_minutes,
    rerouteHours: s.reroute_cooldown_hours,
    connectRetries: s.connect_retries,
    repairReasoning: s.repair_reasoning,
  }
}
function toApi(f: Form): Scheduling {
  const r = Math.round
  // 按套餐 ID 排序（和服务端返回的 JSON 一致，比较有没有改动时用），只留和默认值不同的。
  const changed: Record<string, number> = {}
  for (const p of [...plans.value].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))) {
    const v = r(f.concPlans[p.id] ?? p.concurrency)
    if (v !== p.concurrency) changed[p.id] = v
  }
  return {
    concurrency_plans: changed,
    concurrency: r(f.concOther),
    slot_wait: r(f.slotWait),
    max_attempts: r(f.maxAttempts),
    cooldown_wait: r(f.cooldownWait),
    rate_limit_base: r(f.rlBase),
    rate_limit_max: r(f.rlMax),
    server_error_cooldown: r(f.serverError),
    quota_refresh: f.quotaOn ? r(f.quotaEvery * MIN) : 0,
    low_quota: r(f.lowQuota),
    stream_idle: f.idleOn ? r(f.idleSecs) : 0,
    require_proxy: f.requireProxy,
    strategy: f.strategy,
    reset_window: f.resetWindow,
    reset_tolerance_minutes: r(f.resetTolerance),
    sticky: f.stickyMode !== 'off',
    sticky_mode: f.stickyMode,
    sticky_ttl: r(f.stickyMin * MIN),
    tos_pause: f.tosPause,
    tos_pause_hours: r(f.tosHours),
    upstream_websocket: f.upstreamWs,
    upstream_websocket_wait_ms: r(f.wsWait * MS),
    upstream_websocket_idle: r(f.wsIdle),
    key_queue: r(f.keyQueue),
    key_queue_wait: r(f.keyQueueWait),
    window_open_enabled: f.openOn,
    window_open_cron: f.openCron,
    window_open_model: f.openModel,
    window_open_timezone: f.openTz,
    timezone_rewrite: f.tzRewrite,
    timezone_default: f.tzDefault,
    strip_workspace_git: f.stripGit,
    reset_credit_auto: f.resetAuto,
    reset_credit_max_remaining: r(f.resetMaxRemaining),
    reset_credit_lead_minutes: r(f.resetLead),
    reroute_cooldown_hours: r(f.rerouteHours),
    connect_retries: r(f.connectRetries),
    repair_reasoning: f.repairReasoning,
  }
}

const router = useRouter()
const form = ref<Form | null>(null)
const defaults = ref<Scheduling | null>(null)
const saved = ref('') // 库里当前生效的设置（序列化后），用来判断是否有改动
const error = ref('')
const saving = ref(false)

// 默认客户端画像单独一个接口，和调度设置一起由底部的保存条保存。上游没有画像时 profiles 为空，不显示那张卡片。
const clientProfiles = ref<ClientProfiles>({ profiles: [], default: '' })
const profileChoice = ref('')
function applyProfiles(res: ClientProfiles) {
  clientProfiles.value = res
  profileChoice.value = res.default
}

const schedDirty = computed(() => !!form.value && JSON.stringify(toApi(form.value)) !== saved.value)
const profileDirty = computed(() => profileChoice.value !== clientProfiles.value.default)
// profileUA 是选择框里当前选的画像（含没保存的）发出的 User-Agent。
const profileUA = computed(() => clientProfiles.value.profiles.find((p) => p.id === profileChoice.value)?.user_agent ?? '')
const dirty = computed(() => schedDirty.value || profileDirty.value)
const isDefault = computed(() => !!form.value && !!defaults.value && JSON.stringify(toApi(form.value)) === JSON.stringify(defaults.value))

function inRange(v: number, lo: number, hi: number) {
  return Number.isFinite(v) && v >= lo && v <= hi
}
// 和服务端的取值范围一致，先在界面上提示。
const problem = computed(() => {
  const f = form.value
  if (!f) return ''
  const checks: [boolean, string][] = [
    [Object.values(f.concPlans).every((v) => inRange(v, 1, 64)) && inRange(f.concOther, 1, 64), '并发上限应在 1～64'],
    [inRange(f.slotWait, 0, 120), '等待时间应在 0～120 秒'],
    [inRange(f.keyQueue, 0, 100), '每个密钥最多排队 0～100 个'],
    [inRange(f.keyQueueWait, 0, 120), '密钥排队等待应在 0～120 秒'],
    [!f.idleOn || inRange(f.idleSecs, 30, 600), '流式空闲超时应在 30～600 秒'],
    [inRange(f.wsWait, 0, 15), '建连等待应在 0～15 秒'],
    [inRange(f.wsIdle, 1, 64), '空闲连接应在 1～64 条'],
    [!f.quotaOn || inRange(f.quotaEvery, 5, 120), '额度刷新间隔应在 5～120 分钟'],
    [inRange(f.lowQuota, 0, 50), '避让阈值应在 0～50%'],
    [inRange(f.stickyMin, 5, 1440), '会话粘性的闲置失效应在 5～1440 分钟'],
    [inRange(f.resetTolerance, 0, 1440), '重置优先的容差应在 0～1440 分钟'],
    [inRange(f.maxAttempts, 1, 10), '尝试账号数应在 1～10'],
    [inRange(f.connectRetries, 0, 3), '连不上时重试应在 0～3 次'],
    [inRange(f.cooldownWait, 0, 120), '冷却等待时间应在 0～120 秒'],
    [inRange(f.rlBase, 1, 3600), '瞬时限流的起始冷却应在 1～3600 秒'],
    [inRange(f.rlMax, f.rlBase, 86400), '瞬时限流的冷却上限不能小于起始值，最多 86400 秒'],
    [inRange(f.serverError, 0, 3600), '5xx 休息时间应在 0～3600 秒'],
    [inRange(f.tosHours, 1, 72), '封禁后暂停时长应在 1～72 小时'],
    [!f.openOn || (f.openCron.length > 0 && !!f.openModel), '开启定时开窗时要填时间和模型'],
    [f.openCron.length <= 10, '定时开窗最多 10 条时间'],
    [!openError.value, `定时开窗的时间无效：${openError.value}`],
    [inRange(f.resetMaxRemaining, 0, 50), '自动用卡的额度阈值应在 0～50%'],
    [inRange(f.resetLead, 0, 1440), '自动用卡的到期提前量应在 0～1440 分钟'],
  ]
  return checks.find(([ok]) => !ok)?.[1] ?? ''
})

function apply(res: SchedulingResponse) {
  plans.value = res.plans
  form.value = toForm(res.settings)
  defaults.value = res.defaults
  // 按表单换算一遍再存：库里有已不在套餐列表里的套餐时，不当作有改动。
  saved.value = JSON.stringify(toApi(form.value))
}

function handle(e: unknown) {
  error.value = errorMessage(e)
}

onMounted(async () => {
  try {
    apply(await api.get<SchedulingResponse>('/api/admin/settings/scheduling'))
  } catch (e) {
    handle(e)
  }
})
onMounted(async () => {
  try {
    applyProfiles(await api.get<ClientProfiles>('/api/admin/settings/client-profiles'))
  } catch {
    // 取不到画像就不显示那张卡片，不影响调度设置。
  }
})

async function save() {
  if (!form.value || problem.value) return
  saving.value = true
  try {
    if (schedDirty.value) apply(await api.put<SchedulingResponse>('/api/admin/settings/scheduling', toApi(form.value)))
    if (profileDirty.value) applyProfiles(await api.put<ClientProfiles>('/api/admin/settings/client-profiles', { default: profileChoice.value }))
  } catch (e) {
    toastError('保存账号调度失败', e)
  } finally {
    saving.value = false
  }
}

// 定时开窗：可选的模型（号池里能请求的），接下来几次运行的时间（按表达式和时区向服务端预览）或表达式的错误。
const openModels = ref<string[]>([])
const openNext = ref<number[]>([])
const openError = ref('')
// openTzShown 是界面上说的时区：没存过时是浏览器的。
const openTzShown = computed(() => form.value?.openTz || browserTz)
// touchOpen 在改了定时开窗的设置时把时区换成浏览器的：按保存时浏览器的时区算。
function touchOpen() {
  if (form.value) form.value.openTz = browserTz
}
let previewSeq = 0
let previewTimer: ReturnType<typeof setTimeout> | undefined
watch(
  () => form.value && JSON.stringify([form.value.openCron, openTzShown.value]),
  () => {
    clearTimeout(previewTimer)
    previewTimer = setTimeout(preview, 300)
  },
)
async function preview() {
  const f = form.value
  const seq = ++previewSeq
  if (!f || !f.openCron.length) {
    openNext.value = []
    openError.value = ''
    return
  }
  try {
    const res = await api.post<{ next: number[] }>('/api/admin/settings/scheduling/window-open-preview', {
      cron: f.openCron,
      timezone: openTzShown.value,
    })
    if (seq !== previewSeq) return
    openNext.value = res.next
    openError.value = ''
  } catch (e) {
    if (seq !== previewSeq) return
    openNext.value = []
    openError.value = errorMessage(e)
  }
}
onMounted(async () => {
  try {
    openModels.value = (await api.get<{ models: string[] }>('/api/admin/models')).models
  } catch {
    // 模型列表只是选项，取不到时只能保留已选的。
  }
})
// fmtRun 按定时开窗的时区显示运行时间，如"12月12日周六 08:00"。
function fmtRun(ms: number) {
  return new Intl.DateTimeFormat(undefined, {
    timeZone: openTzShown.value,
    month: 'numeric',
    day: 'numeric',
    weekday: 'short',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  }).format(ms)
}
const openModelOptions = computed(() => {
  const m = form.value?.openModel
  return m && !openModels.value.includes(m) ? [m, ...openModels.value] : openModels.value
})

function discard() {
  form.value = toForm(JSON.parse(saved.value))
  profileChoice.value = clientProfiles.value.default
}

function restoreDefaults() {
  if (defaults.value) form.value = toForm(defaults.value)
}
</script>

<!-- 设置页"账号调度"标签：并发（按套餐）、选号（选号方式、会话粘性）、密钥排队、代理、客户端画像、流式、额度、重试与冷却、封禁保护。 -->
<template>
  <div v-if="form" class="space-y-6">
    <p v-if="error" class="text-sm text-destructive">{{ error }}</p>

    <SettingGrid>
      <!-- 并发：默认只列有账号的套餐，其余的点卡片头的"全部套餐"展开 -->
      <SettingCard title="并发" description="账号没单独设置时按套餐取，单个账号在账号列表里改">
        <template #info>
          <p>一个账号同时处理的请求数，流式请求读完才释放名额。额度小的套餐上限低一些，能少撞限流。</p>
          <p>默认只列号池里有账号的套餐和改过默认值的，其余的点"全部套餐"展开。</p>
          <p>套餐按上游给的套餐代码归类，认不出或还没查到套餐的账号用"其他套餐"。各套餐包括的代码：</p>
          <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
            <template v-for="p in plans" :key="p.id">
              <dt>{{ p.name }}</dt>
              <dd class="wrap-anywhere text-muted-foreground">{{ p.codes.join('、') }}</dd>
            </template>
          </dl>
        </template>
        <template v-if="anyPlanUsed" #actions>
          <Button variant="ghost" size="sm" :aria-expanded="allPlans" @click="allPlans = !allPlans">
            {{ allPlans ? '收起' : `全部套餐（${plans.length}）` }}
            <ChevronDown :class="cn('transition-transform', allPlans && 'rotate-180')" />
          </Button>
        </template>
        <SettingRow v-for="p in shownPlans" :key="p.id" :label="p.name" :description="planHint(p)" :input-id="`sched-conc-${p.id}`">
          <span v-if="form.concPlans[p.id] !== p.concurrency" class="text-xs text-muted-foreground">默认 {{ p.concurrency }}</span>
          <UnitInput :id="`sched-conc-${p.id}`" v-model="form.concPlans[p.id]!" unit="个" :min="1" :max="64" />
        </SettingRow>
        <SettingRow
          :label="plans.length ? '其他套餐' : '每个账号'"
          :description="plans.length ? '认不出或还没查到套餐的' : undefined"
          input-id="sched-conc-other"
        >
          <UnitInput id="sched-conc-other" v-model="form.concOther" unit="个" :min="1" :max="64" />
        </SettingRow>
        <SettingRow label="并发满时最多等待" description="超时返回 429，0 表示不等" input-id="sched-wait">
          <UnitInput id="sched-wait" v-model="form.slotWait" unit="秒" :min="0" :max="120" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="选号">
        <template #info>
          <p>先排除冷却中、并发已满的账号，额度低于避让阈值的先不选。同一对话优先用绑定的账号，没有或它接不了时按选号方式选。</p>
          <p>轮询：能用的账号按顺序轮流。</p>
          <p>智能：按负载、账号剩余的额度、近期失败率和流式首字延迟打分，分数接近的轮流用。失败率和延迟只在内存里统计，重启后清零。</p>
          <p>
            重置优先：先用额度最快重置的账号，只看用过的额度窗口，还没用过的排在后面。长周期比较每周、每月额度的重置时间（快重置时没用完的会浪费），
            短周期比较 5 小时的。容差为 0 时重置时间相差 1 分钟内的算同时，选负载低的；设了容差时，最早重置之后容差以内的账号一起分摊，
            空闲多、剩余额度多的先用，例如 360 分钟是在 6 小时内要重置的几个账号之间分摊。
          </p>
          <p>会话粘性按同一密钥、同一模型、同一会话标识认对话：Claude Code 的会话头、X-Session-Id 或请求里的 prompt_cache_key，都没有时按对话开头的内容认。上游缓存按账号，换号就命中不了。</p>
          <p>优先：原账号 5 分钟内能恢复时只临时借号，下个请求回到它；停用、额度耗尽、冷却较长或额度低时才改绑。</p>
          <p>
            严格：原账号并发满、或在新号预热的请求间隔内时先等它（最多等"并发满时最多等待"），等不到再临时借号；429、5xx
            等短冷却时同优先，临时借号、绑定不变。绑定只在内存里，重启后清空。
          </p>
        </template>
        <SettingRow label="选号方式" :description="strategyHints[form.strategy]">
          <SegmentedControl v-model="form.strategy" :options="strategyOptions" label="选号方式" hide-label />
        </SettingRow>
        <SettingRow v-if="form.strategy === 'reset_first'" label="比较窗口" :description="resetWindowHints[form.resetWindow]">
          <SegmentedControl v-model="form.resetWindow" :options="resetWindowOptions" label="比较窗口" hide-label />
        </SettingRow>
        <SettingRow
          v-if="form.strategy === 'reset_first'"
          label="容差"
          description="这段时间内重置的账号一起分摊，0 表示不分摊"
          input-id="sched-reset-tolerance"
        >
          <UnitInput id="sched-reset-tolerance" v-model="form.resetTolerance" unit="分钟" :min="0" :max="1440" />
        </SettingRow>
        <SettingRow label="会话粘性" :description="stickyHints[form.stickyMode]">
          <SegmentedControl v-model="form.stickyMode" :options="stickyOptions" label="会话粘性" hide-label />
        </SettingRow>
        <SettingRow label="闲置多久后不再粘" description="超过后当作新对话" input-id="sched-sticky-ttl">
          <UnitInput id="sched-sticky-ttl" v-model="form.stickyMin" unit="分钟" :min="5" :max="1440" :disabled="form.stickyMode === 'off'" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="密钥排队">
        <template #info>
          <p>密钥设了并发上限时，超出的请求按先后排队，有名额空出来就放行；排满了或等超时返回 429。</p>
          <p>每分钟请求数满了不排队，直接返回 429，并用 Retry-After 告诉客户端多久后再试。两个上限在"密钥"页给每个密钥单独设。</p>
        </template>
        <SettingRow label="每个密钥最多排队" description="0 表示不排队，满了直接拒绝" input-id="sched-key-queue">
          <UnitInput id="sched-key-queue" v-model="form.keyQueue" unit="个" :min="0" :max="100" />
        </SettingRow>
        <SettingRow label="排队最多等待" description="超时返回 429" input-id="sched-key-wait">
          <UnitInput id="sched-key-wait" v-model="form.keyQueueWait" unit="秒" :min="0" :max="120" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="代理">
        <template #info>
          <p>账号绑定代理后，它的所有请求都经代理出网，代理连不上时不会改成直连。代理在"代理"页管理。</p>
        </template>
        <SettingRow label="只用绑定了代理的账号" description="没绑代理的账号不参与调度" input-id="sched-require-proxy">
          <Switch id="sched-require-proxy" v-model="form.requireProxy" />
        </SettingRow>
      </SettingCard>

      <SettingCard v-if="clientProfiles.profiles.length" title="客户端画像">
        <template #info>
          <p>画像是对上游呈现的官方 Codex CLI 跑在哪个系统上：TLS 握手和 User-Agent 都按这个系统，和官方客户端逐字节一致。</p>
          <p>账号没单独指定时用这里的默认画像；单独指定在账号详情里改。内置默认是 Linux，和常见的部署主机一致。</p>
          <p>同一个账号前后换系统，在上游看来是异常的。已经在用的账号别频繁改，新号导入前定好。</p>
          <p>下面显示的是生成请求的 User-Agent，版本跟着官方正式版走。模型目录、额度、令牌刷新的请求不带末尾括号那段，和官方 CLI 一样。</p>
        </template>
        <SettingRow label="默认画像" description="改了以后跟随默认的账号会一起换系统">
          <Select v-model="profileChoice">
            <SelectTrigger class="w-48 max-w-full" aria-label="默认客户端画像"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="p in clientProfiles.profiles" :key="p.id" :value="p.id">{{ p.label }}</SelectItem>
            </SelectContent>
          </Select>
          <template v-if="profileUA" #below>
            <p class="text-xs wrap-anywhere text-muted-foreground">User-Agent：{{ profileUA }}</p>
          </template>
        </SettingRow>
      </SettingCard>

      <SettingCard title="客户端信息">
        <template #info>
          <p>Codex 客户端每轮会把本机时区写进请求（环境信息里的 timezone）。客户端和账号的出口不在一地时，上游看到的 IP 和时区对不上，打开改写后换成出口的时区。</p>
          <p>出口的时区：账号绑定的代理手动指定的优先，没有时用测试代理时测出的；直连或代理没测出时用默认时区，都没有就不改。</p>
          <p>只改时区，日期和工具的输出（如 date 命令）不改；代理的时区在"代理"页编辑。</p>
          <p>Codex 客户端每轮还会在请求元数据里上报工作区的 Git 信息：仓库路径、远端地址、最新提交、有没有未提交的改动。去掉后和客户端不在 Git 仓库里时一样；模型看不到这部分，不影响回答和缓存，对话里出现的路径不改。</p>
          <p>Claude Code、Chat 客户端不上报这些信息，不受影响。</p>
        </template>
        <SettingRow label="按出口改写时区" description="模型会按出口的时区理解时间" input-id="sched-tz-rewrite">
          <Switch id="sched-tz-rewrite" v-model="form.tzRewrite" />
        </SettingRow>
        <SettingRow label="默认时区" description="直连或代理没测出时区时用" input-id="sched-tz-default">
          <TimezoneCombobox id="sched-tz-default" v-model="form.tzDefault" :disabled="!form.tzRewrite" empty-label="不设置" aria-label="默认时区" />
        </SettingRow>
        <SettingRow label="去掉工作区 Git 信息" description="上游看不到仓库路径、远端地址和提交" input-id="sched-strip-git">
          <Switch id="sched-strip-git" v-model="form.stripGit" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="流式">
        <template #info>
          <p>流式响应不限总时长，但中途上游太久没有数据就断开，释放账号的并发名额。断开时客户端会收到一个错误事件，用量里记为失败。</p>
          <p>上游生成很长的内容时可能一段时间没有数据，超时太短会误断。等待期间网关每 15 秒给客户端发 ping，客户端和反代不会先断开。用量详情的耗时里有每个请求的上游最长空闲。</p>
        </template>
        <SettingRow label="空闲时断开" description="关闭后一直等上游" input-id="sched-idle-on">
          <Switch id="sched-idle-on" v-model="form.idleOn" />
        </SettingRow>
        <SettingRow label="空闲超时" description="两次收到数据的最长间隔" input-id="sched-idle">
          <UnitInput id="sched-idle" v-model="form.idleSecs" unit="秒" :min="30" :max="600" :disabled="!form.idleOn" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="上游 WebSocket">
        <template #info>
          <p>同一对话的请求复用一条连接（官方 Codex CLI 也是这样），后续轮次只发新增的内容。流式和非流式请求都适用，连不上或连得慢时这次请求自动改走 HTTP。</p>
          <p>对话按 Key 和会话标识认，没有会话标识时按对话开头的内容认，都认不出的请求走 HTTP。连接闲置 30 分钟或用满 55 分钟后关掉。</p>
          <p>新对话要先建连接，超过"建连最多等待"还没连上时这次走 HTTP，连接建好后从下一轮起用。等得越久第一轮越可能用上连接，但连得慢时多等的时间会加到这次的延迟上。</p>
          <p>一次性的请求多时，每个都会留下一条只用过一次的连接，所以每个账号的空闲连接有上限。上限太低时，停顿久的对话回来要重新建连。</p>
        </template>
        <SettingRow label="上游用 WebSocket" description="同一对话复用连接，只发新增内容" input-id="sched-upstream-ws">
          <Switch id="sched-upstream-ws" v-model="form.upstreamWs" />
        </SettingRow>
        <SettingRow label="建连最多等待" description="等不到这次走 HTTP，0 表示不等" input-id="sched-ws-wait">
          <UnitInput id="sched-ws-wait" v-model="form.wsWait" unit="秒" :min="0" :max="15" :step="0.1" :disabled="!form.upstreamWs" />
        </SettingRow>
        <SettingRow label="每个账号最多空闲连接" description="多了先关闲置最久的" input-id="sched-ws-idle">
          <UnitInput id="sched-ws-idle" v-model="form.wsIdle" unit="条" :min="1" :max="64" :disabled="!form.upstreamWs" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="额度">
        <template #info>
          <p>后台定期查各账号的套餐和额度窗口（账号列表里显示），每 6 小时刷新一次模型目录。各账号错开时间刷新，不会同时请求上游。用过的额度窗口到了重置时间也会马上重查，用完的账号能及时恢复。</p>
          <p>选号时先避开剩余额度低于阈值的账号（按这个模型适用的窗口里最紧的），都低于时照常选。</p>
        </template>
        <SettingRow label="后台刷新额度" description="关闭后只在同步账号时更新" input-id="sched-quota-on">
          <Switch id="sched-quota-on" v-model="form.quotaOn" />
        </SettingRow>
        <SettingRow label="刷新间隔" input-id="sched-quota-every">
          <UnitInput id="sched-quota-every" v-model="form.quotaEvery" unit="分钟" :min="5" :max="120" :disabled="!form.quotaOn" />
        </SettingRow>
        <SettingRow label="额度低于此值时避让" description="先选别的账号，0 表示不避让" input-id="sched-low-quota">
          <UnitInput id="sched-low-quota" v-model="form.lowQuota" unit="%" :min="0" :max="50" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="定时开窗">
        <template #info>
          <p>额度窗口（如 5 小时）从第一次使用开始计时。到设定的时间给所有可用账号各发一条很短的请求，让空闲的窗口开始计时，早开早重置。</p>
          <p>跳过额度用完的账号、5 小时窗口已在计时（有用量、离重置超过 30 分钟）的账号和目录里没有这个模型的账号。</p>
          <p>时间用 cron 表达式（分 时 日 月 周），可以填几条：0 8 * * * 是每天 8 点，30 13 * * 1-5 是工作日 13:30。按保存时浏览器的时区算。</p>
          <p>开窗请求不记进用量，结果在运维页的后台任务里看。按账号、按窗口的重置后开窗在账号的额度设置里设。</p>
        </template>
        <SettingRow label="定时开窗" description="到点给空闲的账号各发一条短请求" input-id="sched-open-on">
          <Switch id="sched-open-on" v-model="form.openOn" @update:model-value="touchOpen" />
        </SettingRow>
        <SettingRow label="时间（cron）" :description="`按 ${openTzShown} 时区`" input-id="sched-open-cron">
          <div class="w-64 max-w-full">
            <SuggestTagsInput
              id="sched-open-cron"
              v-model="form.openCron"
              :suggestions="[]"
              :delimiter="/[;；]+/"
              :maxlength="255"
              placeholder="如 0 8 * * *，回车添加"
              @update:model-value="touchOpen"
            />
          </div>
        </SettingRow>
        <SettingRow label="模型" description="开窗请求用的模型">
          <Select v-model="form.openModel" @update:model-value="touchOpen">
            <SelectTrigger class="w-64 max-w-full" aria-label="定时开窗的模型"><SelectValue placeholder="选择模型" /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="m in openModelOptions" :key="m" :value="m">{{ m }}</SelectItem>
            </SelectContent>
          </Select>
        </SettingRow>
        <SettingRow v-if="form.openCron.length" label="接下来">
          <span v-if="openError" class="w-64 max-w-full text-sm text-destructive">{{ openError }}</span>
          <span v-else-if="openNext.length" class="w-64 max-w-full text-sm text-muted-foreground tabular-nums">
            {{ openNext.map(fmtRun).join('、') }}
          </span>
          <span v-else class="w-64 max-w-full text-sm text-muted-foreground">没有匹配的时间</span>
        </SettingRow>
      </SettingCard>

      <SettingCard title="重置卡">
        <template #info>
          <p>额度重置卡是上游发给账号的卡，用掉一张，账号用过的额度窗口重新补满。打开后每分钟检查一次，满足任一条就用掉账号最早到期的一张：</p>
          <p>长周期额度（账号共用窗口里周期最长的，如每周）剩余不超过阈值，或到了调度上限；窗口 1 小时内会自己重置的不用。用过一张后，要等这个窗口恢复才会再因额度用卡。</p>
          <p>卡在提前量内到期，并且账号的额度用过（额度全满时上游不扣卡）。</p>
          <p>账号可以在额度弹窗里单独开关。每次用卡发通知，结果在运维页的后台任务里看。</p>
        </template>
        <SettingRow label="自动使用重置卡" description="额度用完或卡快到期时自动用" input-id="sched-reset-auto">
          <Switch id="sched-reset-auto" v-model="form.resetAuto" />
        </SettingRow>
        <SettingRow label="长周期额度剩余不超过" description="0 表示用完才用" input-id="sched-reset-remaining">
          <UnitInput id="sched-reset-remaining" v-model="form.resetMaxRemaining" unit="%" :min="0" :max="50" />
        </SettingRow>
        <SettingRow label="到期前多久用" description="0 表示不按到期用" input-id="sched-reset-lead">
          <UnitInput id="sched-reset-lead" v-model="form.resetLead" unit="分钟" :min="0" :max="1440" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="重试与冷却">
        <template #info>
          <p>上游给了恢复时间的限流按上游时间冷却；额度耗尽冷却到账号额度重置；账号被上游停用、Key 无效直接停用账号。这些规则固定，不在这里调。</p>
          <p>瞬时限流（上游没给恢复时间）从起始值开始冷却，同一账号连续触发就翻倍，到上限为止。</p>
          <p>账号都在冷却、最早的在等待时间内恢复时，先等它恢复再试，不立即返回 429；等完之后的尝试仍算在最多尝试次数里。</p>
          <p>连不上代理或上游时，请求还没发到上游、不耗额度，每隔 1 秒在同一账号上重试，不算在最多尝试次数里。重试完还连不上：代理的问题暂停这个账号 1 分钟，再按最多尝试次数决定换不换号。一次连接超时最长约 30 秒，重试越多客户端等得越久。</p>
          <p>请求发出后才断开的不在同一账号重试：上游可能已经开始生成、扣了额度。</p>
          <p>对话中途换过来源（如别的渠道），或客户端没存下推理的加密内容时，历史里会留下上游认不出的推理条目，之后每一轮都被拒。打开清理后：没有加密内容的发送前去掉，加密内容验证不过的去掉后重发一次。正文和工具调用不动；正常的对话不受影响。</p>
          <p>上游把请求换成其他模型（如账号被标记为有风险）时，这次照常返回，账号的这个模型冷却一段时间并发告警；设成 0 只记录和告警。</p>
        </template>
        <SettingRow label="单次请求最多尝试" description="限流、5xx、连不上时换号重试，1 表示不换号" input-id="sched-attempts">
          <UnitInput id="sched-attempts" v-model="form.maxAttempts" unit="次" :min="1" :max="10" />
        </SettingRow>
        <SettingRow label="连不上时重试" description="请求没发到上游时同账号重试，0 表示不重试" input-id="sched-connect-retries">
          <UnitInput id="sched-connect-retries" v-model="form.connectRetries" unit="次" :min="0" :max="3" />
        </SettingRow>
        <SettingRow label="清理失效的推理条目" description="避免旧对话一直被拒，会丢掉旧推理" input-id="sched-repair-reasoning">
          <Switch id="sched-repair-reasoning" v-model="form.repairReasoning" />
        </SettingRow>
        <SettingRow label="冷却时最多等待" description="快恢复时先等再试，0 表示不等" input-id="sched-cooldown-wait">
          <UnitInput id="sched-cooldown-wait" v-model="form.cooldownWait" unit="秒" :min="0" :max="120" />
        </SettingRow>
        <SettingRow label="瞬时限流冷却" description="连续触发翻倍，到上限为止">
          <UnitInput v-model="form.rlBase" unit="" :min="1" :max="3600" label="瞬时限流起始冷却（秒）" />
          <span class="text-muted-foreground">～</span>
          <UnitInput v-model="form.rlMax" unit="秒" :min="1" :max="86400" label="瞬时限流冷却上限（秒）" />
        </SettingRow>
        <SettingRow label="5xx 后休息" description="这个模型暂停接请求，0 表示不休息" input-id="sched-5xx">
          <UnitInput id="sched-5xx" v-model="form.serverError" unit="秒" :min="0" :max="3600" />
        </SettingRow>
        <SettingRow label="被换模型后冷却" description="这个模型暂停接请求，0 表示只记录告警" input-id="sched-reroute">
          <UnitInput id="sched-reroute" v-model="form.rerouteHours" unit="小时" :min="0" :max="168" />
        </SettingRow>
      </SettingCard>

      <SettingCard title="封禁保护">
        <template #info>
          <p>账号被上游停用（suspended）时，这个账号总会自动停用。开启后整个号池再暂停一段时间：期间不选任何账号，请求直接返回 503，后台也不刷新额度，避免同一批账号接着被连带。</p>
          <p>暂停到时自动恢复，也可以在概览或账号页提前恢复。没有证据表明暂停能避免连带封号，所以默认关。</p>
        </template>
        <SettingRow label="封禁后暂停号池" description="暂停期间所有请求返回 503" input-id="sched-tos-pause">
          <Switch id="sched-tos-pause" v-model="form.tosPause" />
        </SettingRow>
        <SettingRow label="暂停时长" input-id="sched-tos-hours">
          <UnitInput id="sched-tos-hours" v-model="form.tosHours" unit="小时" :min="1" :max="72" :disabled="!form.tosPause" />
        </SettingRow>
      </SettingCard>
    </SettingGrid>

    <!-- 恢复默认值只改表单，和其他修改一样要保存才生效 -->
    <div>
      <Button variant="outline" :disabled="isDefault" @click="restoreDefaults">恢复默认值</Button>
    </div>

    <UnsavedBar :dirty="dirty" :saving="saving" :problem="problem" @save="save" @discard="discard" />
  </div>
</template>
