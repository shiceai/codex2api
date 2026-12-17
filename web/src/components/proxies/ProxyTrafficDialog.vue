<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ArrowDown, ArrowUp } from '@lucide/vue'
import { api, errorMessage, type Proxy, type ProxyTraffic, type TrafficBytes, type TrafficDay } from '@/api/client'
import { useConfirm } from '@/lib/confirm'
import { fmtPeriodStart, trafficSum, trafficTz } from '@/lib/proxy'
import { toastError } from '@/lib/toast'
import { fmtTraffic } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import BaseDialog from '@/components/BaseDialog.vue'
import InfoPopover from '@/components/InfoPopover.vue'
import LoadError from '@/components/LoadError.vue'
import SettingRow from '@/components/settings/SettingRow.vue'
import TrafficChart from './TrafficChart.vue'

// 代理的流量：今日、本期、累计和近 30 天每天的流量；设每月几号开始新的一期（选了就保存），手动重置本期。
// 代理页点"流量"打开，proxy 为空时关闭。改了重置日或重置后触发 changed，由代理页刷新流量列。
const proxy = defineModel<Proxy | null>('proxy', { required: true })
const emit = defineEmits<{ changed: [] }>()
const confirm = useConfirm()

const dayCount = 30
// 关闭时保留最后显示的代理，淡出动画里不变空。
const shown = ref<Proxy | null>(null)
const traffic = ref<ProxyTraffic | null>(null)
const days = ref<TrafficDay[]>([])
const loadError = ref('')
const busy = ref(false)

async function load(id: number) {
  try {
    const res = await api.get<{ traffic: ProxyTraffic; days: TrafficDay[] }>(
      `/api/admin/proxies/${id}/traffic?days=${dayCount}&tz=${encodeURIComponent(trafficTz)}`,
    )
    if (proxy.value?.id !== id) return
    traffic.value = res.traffic
    days.value = res.days ?? []
    loadError.value = ''
  } catch (e) {
    if (proxy.value?.id === id) loadError.value = errorMessage(e)
  }
}
watch(
  proxy,
  (p) => {
    if (!p) return
    if (shown.value?.id !== p.id) {
      traffic.value = null
      days.value = []
      loadError.value = ''
    }
    shown.value = p
    void load(p.id)
  },
  { immediate: true },
)

const stats = computed<{ label: string; b: TrafficBytes | undefined }[]>(() => [
  { label: '今日', b: traffic.value?.today },
  { label: '本期', b: traffic.value?.period },
  { label: '累计', b: traffic.value?.total },
])
const periodText = computed(() => {
  const t = traffic.value
  if (!t) return ''
  const manual = t.reset_at > 0 && t.period_start === t.reset_at
  return `本期从 ${fmtPeriodStart(t.period_start)} 起${manual ? '（手动重置）' : ''}`
})
const cycleDays = Array.from({ length: 31 }, (_, i) => String(i + 1))

async function setCycleDay(v: unknown) {
  const p = shown.value
  const day = Number(v)
  if (!p || !day || day === traffic.value?.cycle_day) return
  busy.value = true
  try {
    await api.put(`/api/admin/proxies/${p.id}/traffic`, { cycle_day: day })
    await load(p.id)
    emit('changed')
  } catch (e) {
    toastError(`设置重置日失败：${p.name}`, e)
  } finally {
    busy.value = false
  }
}

async function reset() {
  const p = shown.value
  if (!p) return
  const ok = await confirm({
    title: `重置 ${p.name} 的本期流量？`,
    description: '从现在起算新的一期，之前的流量仍计入累计和每天的统计；到了重置日会照常开始新的一期。',
    confirmText: '重置',
  })
  if (!ok) return
  busy.value = true
  try {
    await api.post(`/api/admin/proxies/${p.id}/traffic/reset`)
    await load(p.id)
    emit('changed')
  } catch (e) {
    toastError(`重置流量失败：${p.name}`, e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog :open="proxy != null" size="lg" @update:open="(v) => !v && (proxy = null)">
    <template #title>
      <span class="inline-flex items-center gap-1">
        流量
        <InfoPopover label="流量">
          <p>统计服务器和这个代理之间收发的全部字节：生成请求、额度和模型目录查询、令牌刷新、代理测试都算，含 TLS 和代理握手。</p>
          <p>服务商一般按经过代理的流量计费，和这里接近；这里不含 TCP/IP 包头和重传，通常少几个百分点。</p>
          <p>按小时记录，日期按浏览器的时区算。重置日零点开始新的一期，月份没有这一天时按月底。</p>
        </InfoPopover>
      </span>
    </template>
    <template v-if="shown" #description>
      <span class="wrap-anywhere">{{ shown.name }}</span>
    </template>
    <div class="space-y-5">
      <LoadError v-if="loadError" :message="loadError" />
      <div class="grid grid-cols-3 gap-2 sm:gap-3">
        <div v-for="s in stats" :key="s.label" class="min-w-0 rounded-lg bg-muted/50 px-3 py-2.5">
          <div class="text-xs text-muted-foreground">{{ s.label }}</div>
          <div class="text-lg leading-tight font-semibold tabular-nums">{{ s.b ? fmtTraffic(trafficSum(s.b)) : '—' }}</div>
          <div v-if="s.b" class="mt-1 flex flex-wrap gap-x-2 text-xs text-muted-foreground tabular-nums">
            <span class="inline-flex items-center gap-0.5" :title="`上行 ${fmtTraffic(s.b.up)}`"><ArrowUp class="size-3" aria-label="上行" />{{ fmtTraffic(s.b.up) }}</span>
            <span class="inline-flex items-center gap-0.5" :title="`下行 ${fmtTraffic(s.b.down)}`"><ArrowDown class="size-3" aria-label="下行" />{{ fmtTraffic(s.b.down) }}</span>
          </div>
        </div>
      </div>

      <div class="rounded-lg border px-4 py-3">
        <SettingRow label="重置日" :description="periodText || '本期的起点'" input-id="proxy-traffic-cycle">
          <Select :model-value="traffic ? String(traffic.cycle_day) : undefined" :disabled="!traffic || busy" @update:model-value="setCycleDay">
            <SelectTrigger id="proxy-traffic-cycle" class="w-32"><SelectValue placeholder="每月 1 日" /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="d in cycleDays" :key="d" :value="d">每月 {{ d }} 日</SelectItem>
            </SelectContent>
          </Select>
        </SettingRow>
      </div>

      <TrafficChart v-if="days.length" :days="days" />
      <!-- 还没加载完：占住图表的高度，加载后弹窗不跳 -->
      <div v-else class="h-[212px]" aria-hidden="true" />
    </div>
    <template #footer>
      <Button variant="outline" class="sm:mr-auto" :disabled="!traffic || busy" @click="reset">重置本期</Button>
      <Button variant="outline" @click="proxy = null">关闭</Button>
    </template>
  </BaseDialog>
</template>
