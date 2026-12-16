<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Check, CircleAlert, Copy, Download } from '@lucide/vue'
import { api, ApiError, type QuizResult, type UsageDetail, type UsageLog, type UsageRequestSummary, type UsageTransport } from '@/api/client'
import { copyText } from '@/lib/clipboard'
import { toastError } from '@/lib/toast'
import { fmtBytes, fmtDuration, fmtNum, fmtSpan, fmtTime } from '@/lib/utils'
import {
  affinityText,
  clientWS,
  firstTokenOf,
  imageOps,
  imageValue,
  adminKeyName,
  protocolLabel,
  protocolPath,
  rateOf,
  reasoningClass,
  reasoningRemovedText,
  reasoningText,
  resultLabel,
  servedOther,
  sourceHints,
  stopReasonInfo,
  stopReasonRaw,
  upstreamWSText,
  waitOf,
} from '@/lib/usage'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import HttpStatus from '@/components/HttpStatus.vue'
import DegradeBadges from './DegradeBadges.vue'
import KindBadge from './KindBadge.vue'
import DetailFields, { type DetailField } from './DetailFields.vue'
import LatencyBreakdown from './LatencyBreakdown.vue'
import TokenBar from './TokenBar.vue'
import CostBreakdown from './CostBreakdown.vue'
import { fmtCost, tierLabel } from '@/lib/cost'
import { answerSummary, isShort, outcomeLabels } from '@/lib/quiz'
import BaseDialog from '@/components/BaseDialog.vue'

// 用量记录详情弹窗：打开时按 ID 取完整记录。顶部是摘要（状态、模型、类型、推理强度、降智标记）和五个关键数字，
// 失败时紧接着给出失败原因；下面按请求、来源、耗时与 Token 和费用、尝试记录（换过号或失败时）、请求摘要（失败或丢了推理时）、
// 上游原始错误（失败时）分块；生图请求另有一块图片的参数和结果，降智检测的请求另有一块答题结果。字段单列、一行一个，值占满标签以外的宽度。可下载这条记录的 JSON，存了失败请求的正文时也可下载正文。
const id = defineModel<number | null>({ required: true })
const record = ref<UsageLog | null>(null)
const quiz = ref<QuizResult | null>(null)
const error = ref('')

// 只在打开新记录时清空：关闭时保留内容，淡出动画里不会变成空壳闪一下。
watch(id, async (v) => {
  if (v == null) return
  record.value = null
  quiz.value = null
  error.value = ''
  try {
    const res = await api.get<{ record: UsageLog; quiz?: QuizResult }>(`/api/admin/usage/logs/${v}`)
    if (id.value !== v) return
    record.value = res.record
    quiz.value = res.quiz ?? null
  } catch (e) {
    error.value = (e as Error).message
  }
})

const stats = computed(() => {
  const r = record.value
  if (!r) return []
  const rate = rateOf(r)
  const wait = waitOf(r)
  const first = firstTokenOf(r)
  return [
    { label: '总耗时', value: fmtDuration(r.latency_ms) },
    { label: '首字', value: first != null ? fmtDuration(first) : '—', tone: wait.tone, note: wait.note },
    { label: 'Token', value: fmtNum(r.total_tokens) },
    { label: '速率', value: rate.text, tone: rate.tone, note: rate.note },
    { label: '费用', value: fmtCost(r.cost_nanos) },
  ]
})

const amber = 'text-amber-600 dark:text-amber-400'

// modelField 把请求的、实际发出的、上游返回的模型合成一行：相同的只写一次，走了别名写"请求 → 发出"，
// 上游换了模型时琥珀色补上换成的模型。
function modelField(r: UsageLog): DetailField {
  const sent = r.resolved_model || r.request_model
  const value = sent.toLowerCase() === r.request_model.toLowerCase() ? r.request_model : `${r.request_model} → ${sent}`
  if (!servedOther(r)) return { label: '模型', value }
  return { label: '模型', value, extra: `→ 上游换成 ${r.upstream_model}`, extraTone: amber }
}

// transportField 是连接方式一行：客户端和上游各用 HTTP 还是 WebSocket；灰色补充上游的 HTTP 版本，或上游 WebSocket
// 的连接是复用还是新建、发的是新增内容还是完整对话。
function transportField(t: UsageTransport): DetailField {
  const name = (v?: string) => (v === 'websocket' ? 'WebSocket' : 'HTTP')
  const parts = [...(t.client ? [`客户端 ${name(t.client)}`] : []), ...(t.upstream ? [`上游 ${name(t.upstream)}`] : [])]
  const muted = !t.upstream ? undefined : t.upstream === 'websocket' ? upstreamWSText(t) : t.upstream
  return { label: '连接', value: parts.join(' → '), muted }
}

// tierField 是请求的服务档位：显示档位名，请求里的写法不同时（如 priority）灰字附上。
function tierField(tier: string): DetailField {
  const label = tierLabel(tier)
  return { label: '服务档位', value: label, muted: label.toLowerCase() === tier ? undefined : tier }
}

// stopReasonField 是结束原因一行：中文写法，灰色补充原值；回复不完整的用琥珀色。
function stopReasonField(d: UsageDetail): DetailField {
  const info = stopReasonInfo(d.stop_reason, d.upstream_stop_reason)!
  return {
    label: '结束原因',
    value: info.label,
    muted: stopReasonRaw(d.stop_reason, d.upstream_stop_reason),
    tone: info.short ? amber : undefined,
  }
}

const requestInfo = computed<DetailField[]>(() => {
  const r = record.value
  if (!r) return []
  const removed = reasoningRemovedText(r.detail?.reasoning_removed)
  return [
    { label: '接口', value: protocolLabel(r.protocol), muted: protocolPath(r.protocol) },
    modelField(r),
    ...(r.detail?.transport ? [transportField(r.detail.transport)] : []),
    ...(tierLabel(r.service_tier) ? [tierField(r.service_tier)] : []),
    ...(r.web_search_calls > 0 ? [{ label: '联网搜索', value: `${r.web_search_calls} 次` }] : []),
    ...(r.detail?.stop_reason ? [stopReasonField(r.detail)] : []),
    ...(removed ? [{ label: '丢了推理', value: removed, tone: amber }] : []),
  ]
})

// sourceInfo 是来源：账号、会话粘性、密钥、客户端（IP 和 User-Agent 一行，太长截断）、上游请求 ID。
const sourceInfo = computed<DetailField[]>(() => {
  const r = record.value
  if (!r) return []
  const account: DetailField = r.account_email
    ? { label: '账号', value: r.account_email, muted: `#${r.account_id}` }
    : { label: '账号', value: '', muted: r.account_id ? `已删除 #${r.account_id}` : '—' }
  const keyName = r.api_key_name || (r.api_key_prefix ? `${r.api_key_prefix}…` : '')
  const key: DetailField = keyName
    ? { label: '密钥', value: keyName, muted: `#${r.api_key_id}` }
    : r.api_key_id <= 0
      ? { label: '密钥', value: '', muted: `${adminKeyName(r.api_key_id) || `#${r.api_key_id}`}（管理端）` }
      : { label: '密钥', value: '', muted: `已删除 #${r.api_key_id}` }
  const responseID = r.detail?.response_id ?? ''
  return [
    account,
    ...(r.detail?.affinity ? [{ label: '会话', ...affinityText(r.detail.affinity) }] : []),
    key,
    { label: '客户端', value: r.client_ip || '—', muted: r.user_agent || undefined, truncate: true, title: r.user_agent || undefined },
    ...(responseID ? [{ label: '上游请求 ID', value: responseID, mono: true, truncate: true, title: responseID, copy: responseID }] : []),
  ]
})

// imageFields 是生图请求的参数和结果：种类（改图带输入的张数、遮罩）、提示词字数、尺寸、质量、背景、格式（请求写的和
// 上游实际用的不同时写成"请求 → 实际"）、张数、返回图片的大小。
const imageFields = computed<DetailField[]>(() => {
  const im = record.value?.detail?.image
  if (!im) return []
  const param = (label: string, asked?: string, served?: string): DetailField[] => {
    if (!asked && !served) return []
    const value = asked && served && asked !== served ? `${imageValue(asked)} → ${imageValue(served)}` : imageValue((served || asked)!)
    return [{ label, value }]
  }
  const inputs = [im.inputs ? `输入 ${im.inputs} 张` : '', im.mask ? '带遮罩' : ''].filter(Boolean).join(' · ')
  const count: DetailField[] = im.returned
    ? [{ label: '张数', value: `${im.returned} 张`, muted: im.n && im.n !== im.returned ? `请求 ${im.n} 张` : undefined }]
    : im.n
      ? [{ label: '张数', value: `${im.n} 张`, muted: '请求的' }]
      : []
  const format = param('格式', im.format, im.served_format)
  if (format[0] && im.frames) format[0].muted = `${im.frames} 帧`
  return [
    { label: '操作', value: imageOps[im.op] ?? im.op, muted: inputs || undefined },
    { label: '提示词', value: `${fmtNum(im.prompt_chars)} 字` },
    ...param('尺寸', im.size, im.served_size),
    ...param('质量', im.quality, im.served_quality),
    ...param('背景', im.background, im.served_background),
    ...format,
    ...count,
    ...(im.bytes ? [{ label: '图片大小', value: fmtBytes(im.bytes) }] : []),
  ]
})

// quizFields 是降智检测这次答题的结果：题目和标准答案、结果、回答的第一句、推理 Token（偏短时琥珀色，灰字是同一次检测
// 同一道题的中位数）。答题记录每个账号只留最近的，早的对不上时整块不显示。
const outcomeTextTones = { correct: 'text-emerald-700 dark:text-emerald-400', wrong: 'text-red-600 dark:text-red-400', failed: '' }
const quizFields = computed<DetailField[]>(() => {
  const q = quiz.value
  if (!q) return []
  const failed = q.outcome === 'failed'
  const answer = answerSummary(q.answer ?? '')
  return [
    { label: '题目', value: q.question_name || q.question, muted: `答案 ${q.expected}` },
    { label: '结果', value: outcomeLabels[q.outcome], tone: outcomeTextTones[q.outcome], muted: failed ? q.error || q.error_kind : undefined },
    ...(answer ? [{ label: '回答', value: answer, truncate: true, title: answer }] : []),
    ...(failed
      ? []
      : [
          {
            label: '推理',
            value: `${fmtNum(q.reasoning_tokens)} Token`,
            extra: isShort(q) ? '偏短' : undefined,
            extraTone: amber,
            muted: q.reasoning_median ? `同题中位数 ${fmtNum(q.reasoning_median)}` : undefined,
          },
        ]),
  ]
})

// attempts 是尝试记录：只有一次、成功了的不列（顶部已经写着）。
const attempts = computed(() => {
  const list = record.value?.detail?.attempts ?? []
  return list.length > 1 || list.some((a) => a.result !== 'success') ? list : []
})

// itemNames 是请求条目类型的叫法，其余照原样显示。
const itemNames: Record<string, string> = {
  message: '消息',
  reasoning: '推理',
  function_call: '工具调用',
  function_call_output: '工具结果',
  custom_tool_call: '自定义工具调用',
  custom_tool_call_output: '自定义工具结果',
}

// itemsText 是按条目类型的条数，多的在前，如"工具结果 40 · 推理 30 · 消息 12"。
function itemsText(items?: Record<string, number>): string {
  return Object.entries(items ?? {})
    .filter(([, n]) => n > 0)
    .sort((a, b) => b[1] - a[1])
    .map(([k, n]) => `${itemNames[k] ?? k} ${n}`)
    .join(' · ')
}

// requestFields 是失败或丢了推理的请求的结构摘要（不含文字内容）；增量续接时另列实际发出的部分。生图请求的参数在"图片"
// 那块，这里只列大小和输入的图片文件。
const requestFields = computed<DetailField[]>(() => {
  const q: UsageRequestSummary | undefined = record.value?.detail?.request
  if (!q) return []
  const roleNames: Record<string, string> = { user: '用户', assistant: '助手' }
  const roles = Object.entries(q.roles ?? {})
    .filter(([, n]) => n > 0)
    .map(([k, n]) => `${roleNames[k] ?? k} ${n}`)
    .join(' · ')
  const media = (q.media ?? [])
    .flatMap((m) => [
      ...(m.count ? [`${m.mime_type} ×${m.count}（${fmtBytes(m.bytes ?? 0)}）`] : []),
      ...(m.files ? [`${m.mime_type} 文件 ×${m.files}`] : []),
    ])
    .join('、')
  const calls = [q.function_calls ? `调用 ${q.function_calls}` : '', q.function_responses ? `结果 ${q.function_responses}` : '']
    .filter(Boolean)
    .join(' · ')
  const tools = [q.tools ? `${q.tools} 个函数` : '', ...(q.other_tools ?? [])].filter(Boolean).join('、')
  const generation = Object.entries(q.generation ?? {})
    .map(([k, v]) => (v === true ? k : `${k}=${typeof v === 'object' ? JSON.stringify(v) : v}`))
    .join(' · ')
  if (record.value?.detail?.image) return [{ label: '大小', value: fmtBytes(q.bytes) }, { label: '图片文件', value: media || '无' }]
  return [
    { label: '大小', value: fmtBytes(q.bytes) },
    { label: '对话', value: `${q.turns} 条`, muted: roles },
    ...(q.items ? [{ label: '条目', value: itemsText(q.items) || '无' }] : []),
    ...(q.sent ? [{ label: '续接发出', value: `${q.sent.turns} 条`, muted: itemsText(q.sent.items) }] : []),
    { label: '文字', value: `${fmtNum(q.text_chars)} 字` },
    { label: '系统提示', value: q.system_chars ? `${fmtNum(q.system_chars)} 字` : '无' },
    { label: '图片文件', value: media || '无' },
    { label: '工具', value: tools || '无', muted: calls },
    ...(generation ? [{ label: '生成参数', value: generation }] : []),
  ]
})

// rawError 是上游错误原文，是 JSON 时排版一下（截断过的解析不了，原样显示）。
const rawError = computed(() => {
  const raw = record.value?.detail?.error?.raw
  if (!raw) return ''
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
})

const copied = ref(false)
async function copyRequestID(value: string) {
  if (!(await copyText(value))) return
  copied.value = true
  setTimeout(() => (copied.value = false), 1500)
}

function saveJSON(data: unknown, name: string) {
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })
  const a = document.createElement('a')
  a.href = URL.createObjectURL(blob)
  a.download = name
  a.click()
  URL.revokeObjectURL(a.href)
}

function download() {
  const r = record.value
  if (r) saveJSON(r, `usage-${r.request_id || r.id}.json`)
}

// downloadBody 下载存下的失败请求正文（实际发给上游的请求）。正文可能已被清理（条数、占用上限或清空）。
const downloading = ref(false)
async function downloadBody() {
  const r = record.value
  if (!r) return
  downloading.value = true
  try {
    saveJSON(await api.get<unknown>(`/api/admin/usage/logs/${r.id}/request-body`), `request-${r.request_id || r.id}.json`)
  } catch (e) {
    toastError('下载请求正文失败', e instanceof ApiError && e.status === 404 ? new Error('正文已被清理，或没有保存成功') : e)
  } finally {
    downloading.value = false
  }
}
</script>

<template>
  <BaseDialog :open="id != null" title="调用详情" size="2xl" @update:open="(v) => !v && (id = null)">
    <template #description>
      <span class="flex min-h-6 flex-wrap items-center gap-x-2">
        <template v-if="record">
          <span class="tabular-nums">{{ fmtTime(record.created_at) }}</span>
          <template v-if="record.request_id">
            <span aria-hidden="true">·</span>
            <span>请求 ID</span>
            <span class="font-mono text-xs">{{ record.request_id }}</span>
            <Button variant="ghost" size="icon-xs" aria-label="复制请求 ID" @click="copyRequestID(record.request_id)">
              <Check v-if="copied" /><Copy v-else />
            </Button>
          </template>
        </template>
        <template v-else>{{ error ? '加载失败' : '加载中…' }}</template>
      </span>
    </template>

    <div>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
      <div v-else-if="!record" class="h-40" />
      <template v-else>
        <!-- 摘要 -->
        <div class="flex flex-wrap items-center gap-2">
          <HttpStatus :code="record.status_code" />
          <span class="text-base font-semibold wrap-anywhere">{{ record.request_model }}</span>
          <KindBadge :record="record" />
          <Badge variant="outline" class="text-muted-foreground">{{ clientWS(record) ? 'WebSocket' : record.stream ? '流式' : '非流式' }}</Badge>
          <Badge v-if="record.reasoning" variant="outline" :class="reasoningClass(record.reasoning)">
            {{ reasoningText(record.reasoning) }}
          </Badge>
          <Badge v-if="tierLabel(record.service_tier)" variant="outline" class="text-muted-foreground">{{ tierLabel(record.service_tier) }}</Badge>
          <DegradeBadges :record="record" />
        </div>
        <dl class="mt-3 grid grid-cols-3 gap-4 rounded-lg bg-muted/50 px-4 py-3 sm:grid-cols-5">
          <div v-for="s in stats" :key="s.label" :title="s.note || undefined">
            <dt class="text-xs text-muted-foreground">{{ s.label }}</dt>
            <dd :class="['mt-0.5 text-base font-semibold tabular-nums', s.tone]">{{ s.value }}</dd>
          </div>
        </dl>

        <Alert v-if="record.detail?.error" variant="destructive" class="mt-4">
          <CircleAlert />
          <AlertTitle class="flex flex-wrap items-baseline gap-x-2">
            {{ resultLabel(record.detail.error.kind) }}
            <span v-if="record.detail.error.reason" class="font-mono text-xs font-normal">{{ record.detail.error.reason }}</span>
            <span v-if="record.source" class="text-xs font-normal opacity-80">{{ sourceHints[record.source] }}</span>
          </AlertTitle>
          <AlertDescription class="wrap-anywhere">{{ record.detail.error.message || '上游没有给出说明' }}</AlertDescription>
        </Alert>

        <div class="mt-5 divide-y border-t">
          <section class="py-4">
            <h3 class="mb-2.5 text-sm font-semibold">请求</h3>
            <DetailFields :fields="requestInfo" />
          </section>

          <section v-if="imageFields.length" class="py-4">
            <h3 class="mb-2.5 text-sm font-semibold">图片</h3>
            <DetailFields :fields="imageFields" />
          </section>

          <section v-if="quizFields.length" class="py-4">
            <h3 class="mb-2.5 text-sm font-semibold">降智检测</h3>
            <DetailFields :fields="quizFields" />
          </section>

          <section class="py-4">
            <h3 class="mb-2.5 text-sm font-semibold">来源</h3>
            <DetailFields :fields="sourceInfo" />
          </section>

          <!-- 耗时在左，Token 和费用在右，两边高度相近 -->
          <section class="grid gap-x-8 gap-y-5 py-4 last:pb-0 sm:grid-cols-2">
            <div>
              <h3 class="mb-2.5 text-sm font-semibold">耗时</h3>
              <LatencyBreakdown :record="record" />
            </div>
            <div class="space-y-5">
              <div>
                <h3 class="mb-2.5 text-sm font-semibold">Token</h3>
                <TokenBar :record="record" />
              </div>
              <div>
                <h3 class="mb-2.5 text-sm font-semibold">费用</h3>
                <CostBreakdown :record="record" />
              </div>
            </div>
          </section>

          <section v-if="attempts.length" class="py-4 last:pb-0">
            <h3 class="mb-2 text-sm font-semibold">尝试记录</h3>
            <div class="overflow-x-auto">
              <table class="w-full text-xs whitespace-nowrap tabular-nums">
                <thead class="text-muted-foreground">
                  <tr class="border-b">
                    <th class="py-1.5 pr-3 text-left font-normal">#</th>
                    <th class="py-1.5 pr-3 text-left font-normal">账号</th>
                    <th class="py-1.5 pr-3 text-left font-normal">模型</th>
                    <th class="py-1.5 pr-3 text-left font-normal">结果</th>
                    <th class="py-1.5 pr-3 text-left font-normal">状态码</th>
                    <th class="py-1.5 pr-3 text-right font-normal">冷却</th>
                    <th class="py-1.5 text-right font-normal">耗时</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="a in attempts" :key="a.try" class="border-b last:border-0" :title="a.error || ''">
                    <td class="py-1.5 pr-3">{{ a.try }}</td>
                    <td class="max-w-48 truncate py-1.5 pr-3">{{ a.account || `#${a.account_id}` }}</td>
                    <td class="py-1.5 pr-3">{{ a.model }}</td>
                    <td
                      class="py-1.5 pr-3"
                      :class="a.result === 'success' ? 'text-emerald-700 dark:text-emerald-400' : 'text-destructive'"
                    >
                      {{ resultLabel(a.result) }}
                    </td>
                    <td class="py-1.5 pr-3">{{ a.status || '—' }}</td>
                    <td class="py-1.5 pr-3 text-right">{{ a.cooldown_ms ? fmtSpan(a.cooldown_ms) : '—' }}</td>
                    <td class="py-1.5 text-right">{{ fmtDuration(a.duration_ms) }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </section>

          <section v-if="requestFields.length" class="py-4 last:pb-0">
            <h3 class="mb-2.5 text-sm font-semibold">请求摘要 <span class="font-normal text-muted-foreground">不含文字内容</span></h3>
            <DetailFields :fields="requestFields">
              <div v-if="record.status_code !== 200 || record.detail?.request_body" class="flex min-w-0 items-center gap-3">
                <dt class="w-20 shrink-0 text-muted-foreground sm:w-24">正文</dt>
                <dd class="min-w-0">
                  <Button v-if="record.detail?.request_body === 'saved'" variant="outline" size="xs" :disabled="downloading" @click="downloadBody">
                    <Download />下载
                  </Button>
                  <span v-else-if="record.detail?.request_body === 'skipped'" class="text-muted-foreground">没保存：超过每分钟上限</span>
                  <span v-else class="text-muted-foreground">没开保存（设置 → 数据）</span>
                </dd>
              </div>
            </DetailFields>
          </section>

          <section v-if="rawError" class="py-4 last:pb-0">
            <h3 class="mb-2.5 text-sm font-semibold">上游原始错误</h3>
            <pre class="rounded-lg bg-muted/50 px-3 py-2 font-mono text-xs leading-relaxed whitespace-pre-wrap wrap-anywhere">{{
              rawError
            }}</pre>
          </section>
        </div>
      </template>
    </div>

    <template #footer>
      <Button variant="outline" :disabled="!record" @click="download"><Download />下载 JSON</Button>
      <Button @click="id = null">关闭</Button>
    </template>
  </BaseDialog>
</template>
