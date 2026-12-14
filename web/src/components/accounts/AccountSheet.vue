<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { KeyRound, RefreshCw, Stethoscope } from '@lucide/vue'
import { api, type Account, type AccountGroup, type AccountStats, type ClientProfiles, type Proxy, type WarmupState } from '@/api/client'
import AccountGroupPicker from './AccountGroupPicker.vue'
import AccountTagsPicker from './AccountTagsPicker.vue'
import { cn, fmtAgo, fmtDuration, fmtNum, fmtShortTime, fmtSpan, fmtTime } from '@/lib/utils'
import { fmtPercent, isLow, quotaStale } from '@/lib/quota'
import { accountLabel, planExpiry, tierLabel } from '@/lib/plan'
import { fmtCost } from '@/lib/cost'
import { resultLabel } from '@/lib/usage'
import { Button } from '@/components/ui/button'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import DotBadge from '@/components/DotBadge.vue'
import HttpStatus from '@/components/HttpStatus.vue'
import PlanBadge from '@/components/PlanBadge.vue'
import QuotaMeter from '@/components/QuotaMeter.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'
import StatusBadge from '@/components/StatusBadge.vue'
import CooldownList from '@/components/CooldownList.vue'
import UsageDetailDialog from '@/components/usage/UsageDetailDialog.vue'
import ProbeDialog from './ProbeDialog.vue'
import AccountProxyPicker from './AccountProxyPicker.vue'
import AccountConcurrencyPicker from './AccountConcurrencyPicker.vue'
import AccountProfilePicker from './AccountProfilePicker.vue'
import AccountResetCredits from './AccountResetCredits.vue'

// 账号详情：在账号列表点账号打开（右侧面板，手机上占满）。先是当前状态（额度窗口、冷却），再是所选时间范围内的
// 调用情况（按每次上游尝试统计：次数、成功率、平均耗时、各模型明细、最近错误，错误可打开调用详情），最后是账号信息。
// 能用的模型不在这里展开，额度下面的"全部模型"触发 models，由账号页打开模型弹窗。
const account = defineModel<Account | null>('account', { required: true })
// quotaRefresh 是后台刷新额度的间隔（秒）。groups 是账号分组，tagSuggestions 是所有账号上的标签（改标签时联想）。
const props = defineProps<{
  lowQuota: number
  quotaRefresh: number
  // defaultConcurrency 是账号套餐档次的默认并发上限（账号没单独设置时用它）。
  defaultConcurrency: number
  inFlight: number
  // warmup 是新号预热的情况（预热中并发上限被压低），没在预热时为空。
  warmup?: WarmupState
  syncing: boolean
  proxies: Proxy[]
  groups: AccountGroup[]
  tagSuggestions: string[]
  // clientProfiles 是可选的客户端画像和全局默认，上游没有画像时 profiles 为空（不显示这一行）。
  clientProfiles: ClientProfiles
}>()
// changed：检测改变了账号状态（冷却、停用、启用），列表要刷新。
const emit = defineEmits<{ sync: [id: number]; changed: []; models: []; quota: []; reauthorize: [] }>()

// 关闭时保留最后显示的账号，淡出动画里不变空。
const shown = ref<Account | null>(null)
watch(account, (a) => a && (shown.value = a), { immediate: true })
// capOf 是窗口的调度上限（百分比），没设时为 0。
const capOf = (name: string) => shown.value?.quota_settings?.[name]?.limit ?? 0
// openOf 是窗口重置后开窗用的模型，没设时为空。
const openOf = (name: string) => shown.value?.quota_settings?.[name]?.open_model ?? ''
// expiry 是订阅快到期、已过期的提示（同账号列表的标签）。
const expiry = computed(() => (shown.value ? planExpiry(shown.value) : null))
// profileUA 是账号实际用的画像（单独指定的，否则全局默认）发出的 User-Agent。
const profileUA = computed(() => {
  const id = shown.value?.profile || props.clientProfiles.default
  return props.clientProfiles.profiles.find((p) => p.id === id)?.user_agent ?? ''
})

type RangeKey = '24h' | '7d'
const ranges: { value: RangeKey; label: string; ms: number }[] = [
  { value: '24h', label: '24 小时', ms: 86400_000 },
  { value: '7d', label: '7 天', ms: 7 * 86400_000 },
]
const range = ref<RangeKey>('24h')
const stats = ref<AccountStats | null>(null)
const loading = ref(false)
const error = ref('')
const detailId = ref<number | null>(null)
const probeOpen = ref(false)

// 换账号时清空旧数据；只换时间范围时保留原内容、稍微变淡，取到后替换。
let lastID: number | null = null
watch(
  [() => account.value?.id, range],
  async ([id]) => {
    if (id == null) return
    if (id !== lastID) stats.value = null
    lastID = id
    error.value = ''
    loading.value = true
    const since = Date.now() - (ranges.find((r) => r.value === range.value)?.ms ?? 0)
    try {
      const res = await api.get<AccountStats>(`/api/admin/accounts/${id}/stats?since=${since}`)
      if (account.value?.id === id) stats.value = res
    } catch (e) {
      error.value = (e as Error).message
    } finally {
      loading.value = false
    }
  },
  { immediate: true },
)

const summary = computed(() => {
  const models = stats.value?.models ?? []
  const attempts = models.reduce((s, m) => s + m.attempts, 0)
  const success = models.reduce((s, m) => s + m.success, 0)
  const totalMs = models.reduce((s, m) => s + m.avg_ms * m.success, 0)
  return { attempts, success, rate: attempts ? success / attempts : null, avgMs: success ? totalMs / success : null }
})
function fmtRate(success: number, attempts: number): string {
  if (!attempts) return '—'
  const v = (success / attempts) * 100
  return `${v === 100 || v === 0 ? v : v.toFixed(1)}%`
}
const concurrencyText = computed(() =>
  shown.value?.max_concurrency
    ? String(shown.value.max_concurrency)
    : `${props.defaultConcurrency}（跟随 ${tierLabel(shown.value?.tier)} 默认）`,
)
</script>

<template>
  <Sheet :open="!!account" @update:open="(v) => !v && (account = null)">
    <SheetContent class="gap-0 p-0 data-[side=right]:w-full data-[side=right]:sm:max-w-xl">
      <template v-if="shown">
        <SheetHeader class="gap-2 border-b px-6 py-4">
          <SheetTitle class="truncate pr-8">{{ accountLabel(shown) }}</SheetTitle>
          <SheetDescription as="div" class="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span v-if="shown.name && shown.name !== accountLabel(shown)">{{ shown.name }}</span>
            <PlanBadge :plan="shown.plan" :checked-at="shown.quota_refreshed_at" :expires-at="shown.plan_expires_at" class="text-foreground" />
            <StatusBadge :enabled="shown.status === 'enabled'" :reason="shown.disabled_reason" />
          </SheetDescription>
          <div class="flex gap-2 pt-1">
            <Button variant="outline" size="sm" @click="probeOpen = true"><Stethoscope />检测</Button>
            <Button variant="outline" size="sm" :disabled="syncing" @click="emit('sync', shown.id)">
              <RefreshCw :class="syncing && 'animate-spin'" />同步
            </Button>
            <Button variant="outline" size="sm" @click="emit('reauthorize')"><KeyRound />重新授权</Button>
          </div>
        </SheetHeader>

        <ScrollArea class="min-h-0 flex-1">
          <div class="divide-y px-6">
            <!-- 当前额度 -->
            <section class="py-5">
              <div class="mb-2 flex items-baseline justify-between gap-3">
                <h3 class="text-sm font-semibold">额度</h3>
                <span
                  v-if="shown.quota_refreshed_at"
                  :class="['text-xs', quotaStale(shown, quotaRefresh) ? 'text-amber-600 dark:text-amber-400' : 'text-muted-foreground']"
                  :title="fmtTime(shown.quota_refreshed_at)"
                >
                  更新于 {{ fmtAgo(shown.quota_refreshed_at) }}<template v-if="quotaStale(shown, quotaRefresh)"> · 可能已过期</template>
                </span>
              </div>
              <div class="space-y-2.5 rounded-lg border px-4 py-3 text-sm">
                <!-- 每个额度窗口一行：名称、剩余比例的进度条和百分比（低于避让阈值标红），下面是适用的模型和重置时间 -->
                <div v-for="w in shown.quota" :key="w.name" class="space-y-1">
                  <div class="flex items-center gap-3">
                    <span class="w-16 shrink-0 truncate" :title="w.name">{{ w.name }}</span>
                    <QuotaMeter :value="w.remaining" class="h-1.5 flex-1" />
                    <span :class="['w-16 shrink-0 text-right tabular-nums', isLow(w.remaining, lowQuota) && 'text-destructive']">剩余 {{ fmtPercent(w.remaining) }}</span>
                  </div>
                  <div
                    v-if="w.models?.length || w.reset_at || capOf(w.name) || openOf(w.name)"
                    class="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground tabular-nums"
                  >
                    <span v-if="w.models?.length">适用 {{ w.models.join('、') }}</span>
                    <span v-if="w.reset_at">{{ fmtTime(w.reset_at) }} 重置</span>
                    <span v-if="shown.quota_capped?.includes(w.name)" class="text-amber-600 dark:text-amber-400">到了调度上限 {{ capOf(w.name) }}%，暂停派发</span>
                    <span v-else-if="capOf(w.name)">调度上限 {{ capOf(w.name) }}%</span>
                    <span v-if="openOf(w.name) && !w.models?.length">重置后用 {{ openOf(w.name) }} 开窗</span>
                  </div>
                </div>
                <p v-if="!shown.quota" class="text-muted-foreground">还没查到额度，同步后显示</p>
                <p v-else-if="!shown.quota.length" class="text-muted-foreground">上游没有给出额度</p>
                <div class="flex gap-4">
                  <Button variant="link" size="xs" class="h-auto px-0" @click="emit('models')">全部模型（{{ shown.models?.length ?? 0 }}）</Button>
                  <Button variant="link" size="xs" class="h-auto px-0" @click="emit('quota')">额度设置</Button>
                </div>
              </div>
            </section>

            <!-- 额度重置卡：上游有重置卡、查到过张数时显示 -->
            <AccountResetCredits v-if="shown.reset_credits != null" :account="shown" @changed="emit('changed')" />

            <!-- 冷却中的模型 -->
            <section v-if="shown.cooldowns?.length" class="py-5">
              <h3 class="mb-2 text-sm font-semibold">冷却中</h3>
              <div class="overflow-hidden rounded-lg border">
                <CooldownList :account="shown" />
              </div>
            </section>

            <!-- 调用情况：按每次上游尝试统计 -->
            <section class="py-5">
              <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
                <h3 class="text-sm font-semibold">调用情况</h3>
                <SegmentedControl v-model="range" :options="ranges" label="时间范围" hide-label />
              </div>
              <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
              <div v-else-if="!stats" class="h-32" />
              <div v-else :class="cn('space-y-5 transition-opacity duration-200', loading && 'opacity-60')">
                <dl class="grid grid-cols-2 gap-4 rounded-lg bg-muted/50 px-4 py-3 sm:grid-cols-4">
                  <div>
                    <dt class="text-xs text-muted-foreground">上游尝试</dt>
                    <dd class="mt-0.5 text-base font-semibold tabular-nums">{{ fmtNum(summary.attempts) }}</dd>
                  </div>
                  <div>
                    <dt class="text-xs text-muted-foreground">成功率</dt>
                    <dd class="mt-0.5 text-base font-semibold tabular-nums">{{ fmtRate(summary.success, summary.attempts) }}</dd>
                  </div>
                  <div>
                    <dt class="text-xs text-muted-foreground">平均耗时</dt>
                    <dd class="mt-0.5 text-base font-semibold tabular-nums">{{ summary.avgMs == null ? '—' : fmtDuration(Math.round(summary.avgMs)) }}</dd>
                  </div>
                  <div>
                    <dt class="text-xs text-muted-foreground">费用</dt>
                    <dd class="mt-0.5 text-base font-semibold tabular-nums">{{ fmtCost(stats.cost_nanos) }}</dd>
                  </div>
                </dl>
                <p class="-mt-3 text-xs text-muted-foreground">
                  换号前失败的尝试也算在这个账号上；平均耗时只算成功的尝试，流式算到结束；费用按官方价估算，算最终由这个账号完成的请求。
                </p>

                <div v-if="stats.models.length">
                  <h4 class="mb-1.5 text-xs font-semibold text-muted-foreground">各模型</h4>
                  <table class="w-full text-sm whitespace-nowrap tabular-nums">
                    <thead class="text-xs text-muted-foreground">
                      <tr class="border-b">
                        <th class="w-full py-1.5 pr-3 text-left font-normal">模型</th>
                        <th class="py-1.5 pr-3 text-right font-normal">尝试</th>
                        <th class="py-1.5 pr-3 text-right font-normal">成功率</th>
                        <th class="py-1.5 text-right font-normal">平均耗时</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr v-for="m in stats.models" :key="m.model" class="border-b last:border-0">
                        <td class="max-w-0 truncate py-1.5 pr-3" :title="m.model">{{ m.model }}</td>
                        <td class="py-1.5 pr-3 text-right">{{ fmtNum(m.attempts) }}</td>
                        <td :class="['py-1.5 pr-3 text-right', m.success < m.attempts && 'text-amber-700 dark:text-amber-400']">
                          {{ fmtRate(m.success, m.attempts) }}
                        </td>
                        <td class="py-1.5 text-right">{{ m.success ? fmtDuration(Math.round(m.avg_ms)) : '—' }}</td>
                      </tr>
                    </tbody>
                  </table>
                </div>
                <p v-else class="py-4 text-center text-sm text-muted-foreground">这段时间没有经过这个账号的调用</p>

                <div v-if="stats.recent_errors.length">
                  <h4 class="mb-1.5 text-xs font-semibold text-muted-foreground">最近错误</h4>
                  <ul class="divide-y text-sm">
                    <li v-for="(e, i) in stats.recent_errors" :key="i" class="py-2">
                      <div class="flex items-center gap-2">
                        <span class="shrink-0 text-muted-foreground tabular-nums" :title="fmtTime(e.created_at)">{{ fmtShortTime(e.created_at) }}</span>
                        <span class="min-w-0 truncate">{{ e.model }}</span>
                        <HttpStatus v-if="e.status" :code="e.status" class="shrink-0" />
                        <span class="shrink-0 whitespace-nowrap text-destructive">{{ resultLabel(e.result) }}</span>
                        <Button variant="link" size="xs" class="ml-auto h-auto shrink-0 px-0" @click="detailId = e.usage_id">详情</Button>
                      </div>
                      <p v-if="e.error || e.cooldown_ms" class="mt-0.5 truncate text-xs text-muted-foreground" :title="e.error">
                        <template v-if="e.cooldown_ms">冷却 {{ fmtSpan(e.cooldown_ms) }}<template v-if="e.error"> · </template></template>{{ e.error }}
                      </p>
                    </li>
                  </ul>
                </div>
              </div>
            </section>

            <!-- 账号信息 -->
            <section class="py-5">
              <h3 class="mb-2.5 text-sm font-semibold">账号信息</h3>
              <dl class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
                <!-- 分组、标签：点击弹出选择器，选了立即保存（和账号列表一样） -->
                <dt class="text-muted-foreground">分组</dt>
                <dd><AccountGroupPicker :account="shown" :groups="groups" :class="shown.group_id && '-ml-1.5'" @changed="emit('changed')" /></dd>
                <dt class="text-muted-foreground">标签</dt>
                <dd><AccountTagsPicker :account="shown" :suggestions="tagSuggestions" @changed="emit('changed')" /></dd>
                <dt class="text-muted-foreground">标识</dt>
                <dd class="font-mono text-xs leading-5 wrap-anywhere">{{ shown.hint || '—' }}</dd>
                <dt class="text-muted-foreground">并发</dt>
                <dd>
                  <!-- 当前进行中 / 上限（当前为 0 时灰色），点击修改上限（和账号列表一样） -->
                  <AccountConcurrencyPicker
                    :account="shown"
                    :in-flight="inFlight"
                    :limit="warmup?.limit ?? (shown.max_concurrency || defaultConcurrency)"
                    :default-concurrency="defaultConcurrency"
                    :tier="shown.tier"
                    :warmup="warmup"
                    class="-ml-1.5"
                    @changed="emit('changed')"
                  >
                    <span :class="inFlight ? undefined : 'text-muted-foreground'">{{ inFlight }}</span>
                    <span class="text-muted-foreground">&nbsp;/&nbsp;</span>{{ concurrencyText }}
                  </AccountConcurrencyPicker>
                </dd>
                <dt class="text-muted-foreground">代理</dt>
                <dd class="flex min-w-0 items-center gap-2">
                  <AccountProxyPicker :account="shown" :proxies="proxies" class="-ml-1.5" @changed="emit('changed')" />
                  <span v-if="shown.proxy" class="truncate text-muted-foreground">{{ shown.proxy.name }}</span>
                </dd>
                <template v-if="clientProfiles.profiles.length">
                  <!-- 对上游呈现的客户端（跑在哪个系统上），点击修改，选了立即保存 -->
                  <dt class="text-muted-foreground">客户端画像</dt>
                  <dd class="min-w-0">
                    <AccountProfilePicker
                      :account="shown"
                      :profiles="clientProfiles.profiles"
                      :default-profile="clientProfiles.default"
                      class="-ml-1.5"
                      @changed="emit('changed')"
                    />
                    <p v-if="profileUA" class="mt-0.5 text-xs wrap-anywhere text-muted-foreground">{{ profileUA }}</p>
                  </dd>
                </template>
                <template v-if="shown.status !== 'enabled' && shown.disabled_reason">
                  <dt class="text-muted-foreground">停用原因</dt>
                  <dd class="wrap-anywhere">{{ shown.disabled_reason }}</dd>
                </template>
                <template v-if="shown.plan_expires_at">
                  <dt class="text-muted-foreground">订阅到期</dt>
                  <dd class="flex flex-wrap items-center gap-x-2 gap-y-1 tabular-nums">
                    {{ fmtTime(shown.plan_expires_at) }}
                    <DotBadge v-if="expiry" :tone="expiry.tone">{{ expiry.label }}</DotBadge>
                  </dd>
                </template>
                <dt class="text-muted-foreground">添加于</dt>
                <dd class="tabular-nums">{{ fmtTime(shown.created_at) }}</dd>
                <dt class="text-muted-foreground">最近同步</dt>
                <dd class="tabular-nums">{{ shown.synced_at ? fmtTime(shown.synced_at) : '未同步' }}</dd>
                <template v-if="shown.quota_refreshed_at">
                  <dt class="text-muted-foreground">额度查询</dt>
                  <dd class="tabular-nums">{{ fmtTime(shown.quota_refreshed_at) }}</dd>
                </template>
              </dl>
            </section>
          </div>
        </ScrollArea>
      </template>
    </SheetContent>
  </Sheet>
  <UsageDetailDialog v-model="detailId" />
  <ProbeDialog v-if="shown" v-model:open="probeOpen" :account="shown" @changed="emit('changed')" />
</template>
