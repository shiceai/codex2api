<script setup lang="ts">
import { computed } from 'vue'
import type { UsageLog } from '@/api/client'
import { firstTokenOf, waitOf } from '@/lib/usage'
import { fmtDuration } from '@/lib/utils'

// 一条用量的耗时明细：上游自报的处理时长、请求阶段（首字即上游开始响应、首个输出、生成、总耗时）、传输阶段（Key 排队、
// 等冷却、选号、取令牌、连接、请求发出、首个上游帧、流式的上游最长空闲、并发占用）。首字按快慢上色，档位写在请求阶段
// 下面。耗时悬浮和详情弹窗共用。老记录没有详情时只有首字和总耗时。
const props = defineProps<{ record: UsageLog }>()

interface Row {
  label: string
  value: string
  strong?: boolean
  tone?: string
}
interface Section {
  title: string
  source: string
  rows: Row[]
  note?: string
}

const sections = computed<Section[]>(() => {
  const r = props.record
  const t = r.detail?.timings
  const wait = waitOf(r)
  const out: Section[] = []
  if (t?.upstream_ms != null) {
    out.push({
      title: '上游',
      source: 'Server-Timing',
      rows: [{ label: r.stream ? '首段处理' : '处理耗时', value: fmtDuration(t.upstream_ms) }],
    })
  }
  const req: Row[] = []
  const first = firstTokenOf(r)
  if (first != null) req.push({ label: '首字（上游开始响应）', value: fmtDuration(first), tone: wait.tone })
  // 首个输出：第一个增量（含思考摘要），推理模型要先想一会儿，是客户端实际等到内容的时间。
  if (t?.first_text_ms != null) req.push({ label: '首个输出', value: fmtDuration(t.first_text_ms) })
  if (first != null) req.push({ label: '生成', value: fmtDuration(Math.max(0, r.latency_ms - first)) })
  req.push({ label: '总耗时', value: fmtDuration(r.latency_ms), strong: true })
  out.push({ title: '请求阶段', source: '本地', rows: req, note: wait.note && `首字${wait.note}` })
  if (t) {
    const tr: Row[] = []
    if (t.key_wait_ms != null) tr.push({ label: '密钥排队', value: fmtDuration(t.key_wait_ms) })
    if (t.cooldown_wait_ms != null) tr.push({ label: '等冷却', value: fmtDuration(t.cooldown_wait_ms) })
    if (t.acquire_ms != null) tr.push({ label: '选号等待', value: fmtDuration(t.acquire_ms) })
    if (t.token_ms != null) tr.push({ label: '取令牌', value: fmtDuration(t.token_ms) })
    if (t.conn_reused != null) {
      tr.push({ label: '上游连接', value: t.conn_reused ? '复用' : `新建 ${fmtDuration(t.conn_ms ?? 0)}` })
    }
    if (t.sent_ms != null) tr.push({ label: '请求发出', value: fmtDuration(t.sent_ms) })
    if (t.first_event_ms != null) tr.push({ label: '首个上游帧', value: fmtDuration(t.first_event_ms) })
    if (t.max_gap_ms != null) tr.push({ label: '上游最长空闲', value: fmtDuration(t.max_gap_ms) })
    const slot = r.detail?.slot
    if (slot) tr.push({ label: '账号并发', value: `${slot.in_use} / ${slot.limit}` })
    if (tr.length) out.push({ title: '传输阶段', source: '本地', rows: tr })
  }
  return out
})
</script>

<template>
  <div class="divide-y text-xs tabular-nums">
    <section v-for="s in sections" :key="s.title" class="py-2 first:pt-0 last:pb-0">
      <div class="mb-1.5 flex items-center justify-between gap-4">
        <span class="font-semibold">{{ s.title }}</span>
        <span class="rounded bg-muted px-1.5 py-0.5 text-[11px] text-muted-foreground">{{ s.source }}</span>
      </div>
      <dl class="space-y-1">
        <div v-for="row in s.rows" :key="row.label" class="flex justify-between gap-6">
          <dt class="text-muted-foreground">{{ row.label }}</dt>
          <dd :class="[row.strong && 'font-semibold', row.tone]">{{ row.value }}</dd>
        </div>
      </dl>
      <p v-if="s.note" class="mt-1.5 text-muted-foreground">{{ s.note }}</p>
    </section>
  </div>
</template>
