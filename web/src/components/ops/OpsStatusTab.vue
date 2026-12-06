<script setup lang="ts">
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { Clock, Cpu, HardDrive, MemoryStick, RefreshCw, Server, Gauge } from '@lucide/vue'
import { api, errorMessage, type OpsStatus } from '@/api/client'
import { deploymentText, diskColor, fmtPercent, problems } from '@/lib/ops'
import { useAutoRefresh } from '@/lib/refresh'
import { fmtBytes, fmtNum, fmtShortTime, fmtSpan, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import LoadError from '@/components/LoadError.vue'
import PageActions from '@/components/PageActions.vue'
import OpsCheckList from './OpsCheckList.vue'
import OpsTrend from './OpsTrend.vue'

// 运维页"状态"：体检、指标和最近一小时的趋势、服务、存储、进程和主机。每 15 秒刷新（页面可见时）。
// 主机指标、常驻内存、打开文件数只有 Linux 读得到，读不到的显示"不可用"，不显示 0。
// Linux 上读不到主机指标是服务限制了 /proc（如 systemd 的 ProcSubset=pid，旧版安装脚本生成的服务文件带它）。
const data = ref<OpsStatus | null>(null)
const error = ref('')

async function load(): Promise<boolean> {
  try {
    data.value = await api.get<OpsStatus>('/api/admin/ops/status')
    error.value = ''
    return true
  } catch (e) {
    error.value = errorMessage(e)
    return false
  }
}
const { refreshing, updatedAt, refresh } = useAutoRefresh(load, 15_000)

const issues = computed(() => problems(data.value?.checks ?? []))
// 体检卡片的说明：有警告、错误时写几项要处理；只有提示时写没有要处理的；都正常时写全部正常。
const checkSummary = computed(() => {
  const list = data.value?.checks ?? []
  if (issues.value.length) return `${issues.value.length} 项需要处理`
  return list.some((c) => c.level !== 'ok') ? '没有需要处理的问题' : '全部正常'
})
const fmtCores = (n: number) => (Number.isInteger(n) ? `${n}` : n.toFixed(1))
const pct = (part: number, total: number) => (total > 0 ? (part / total) * 100 : null)
const hostMissing = computed(() => (data.value?.service.os === 'linux' ? '服务限制了 /proc' : '只有 Linux 读得到'))

const tiles = computed(() => {
  const d = data.value
  if (!d) return []
  const p = d.metrics.process
  const h = d.metrics.host
  const lim = d.metrics.limits
  const disk = d.metrics.disk
  const mem = lim?.mem_limit != null
    ? {
        label: '容器内存',
        value: fmtPercent(lim.mem_used != null ? pct(lim.mem_used, lim.mem_limit) : null),
        hint: `${lim.mem_used != null ? fmtBytes(lim.mem_used) : '不可用'} / 上限 ${fmtBytes(lim.mem_limit)}`,
      }
    : h && h.mem_total > 0
      ? {
          label: '主机内存',
          value: fmtPercent(pct(h.mem_total - h.mem_available, h.mem_total)),
          hint: `可用 ${fmtBytes(h.mem_available)} / 共 ${fmtBytes(h.mem_total)}`,
        }
      : { label: '主机内存', value: '不可用', hint: hostMissing.value }
  return [
    { label: '进程 CPU', value: fmtPercent(p.cpu_percent), hint: `可用 ${fmtCores(p.cores)} 核`, icon: Cpu },
    {
      label: '进程内存',
      value: fmtBytes(p.rss ?? p.go_bytes),
      hint: p.rss != null ? `Go 堆 ${fmtBytes(p.heap_bytes)}` : 'Go 运行时占用，读不到常驻内存',
      icon: MemoryStick,
    },
    {
      label: '主机 CPU',
      value: h ? fmtPercent(h.cpu_percent) : '不可用',
      hint: h ? `负载 ${h.load.map((v) => v.toFixed(2)).join(' / ')}` : hostMissing.value,
      icon: Gauge,
    },
    { ...mem, icon: Server },
    {
      label: '磁盘剩余',
      value: disk ? fmtBytes(disk.avail) : '不可用',
      hint: disk ? `共 ${fmtBytes(disk.total)}，剩余 ${fmtPercent(pct(disk.avail, disk.total))}` : '读不到数据目录所在磁盘',
      icon: HardDrive,
    },
    { label: '运行时长', value: fmtSpan(Date.now() - d.service.started_at), hint: `启动于 ${fmtShortTime(d.service.started_at)}`, icon: Clock },
  ]
})

const windowMs = computed(() => (data.value ? data.value.sample_interval_ms * 360 : 3_600_000))
const cpuSeries = computed(() => {
  const s = [{ label: '进程', color: 'var(--cat-1)' }]
  if (data.value?.metrics.host) s.push({ label: '主机', color: 'var(--cat-2)' })
  return s
})
const cpuPoints = computed(() => (data.value?.history ?? []).map((p) => ({ at: p.at, values: [p.cpu, p.host_cpu] })))
// 存储卡片的磁盘：剩余、已用比例和用量条颜色。
const disk = computed(() => {
  const d = data.value?.metrics.disk
  if (!d || d.total <= 0) return null
  return { ...d, usedPct: ((d.total - d.avail) / d.total) * 100, color: diskColor(d) }
})

// 内存按 MB 画，纵轴刻度是整数 MB。
const MB = 2 ** 20
const memPoints = computed(() => (data.value?.history ?? []).map((p) => ({ at: p.at, values: [p.mem / MB] })))
const pctTick = (v: number) => `${Math.round(v)}%`
const mbText = (v: number) => fmtBytes(v * MB)
const mbTick = (v: number) => (v === 0 ? '0' : v >= 1024 ? `${+(v / 1024).toFixed(1)} GB` : `${v} MB`)
</script>

<template>
  <div class="space-y-6">
    <PageActions>
      <span v-if="updatedAt" class="hidden text-xs text-muted-foreground tabular-nums @md/main:inline">更新于 {{ fmtShortTime(updatedAt) }}</span>
      <Tooltip>
        <TooltipTrigger as-child>
          <Button variant="outline" size="icon-sm" aria-label="刷新" :aria-busy="refreshing" @click="refresh">
            <RefreshCw :class="refreshing && 'animate-spin'" />
          </Button>
        </TooltipTrigger>
        <TooltipContent>刷新，每 15 秒自动刷新</TooltipContent>
      </Tooltip>
    </PageActions>

    <LoadError v-if="error" :message="error" />

    <template v-if="data">
      <Card class="gap-4">
        <CardHeader>
          <CardTitle>体检</CardTitle>
          <CardDescription>{{ checkSummary }}</CardDescription>
        </CardHeader>
        <CardContent>
          <OpsCheckList :checks="data.checks" />
        </CardContent>
      </Card>

      <!-- 六张指标卡片，排法和概览一样：窄时两列，中等三列，够宽时一行 -->
      <div class="grid grid-cols-2 gap-3 sm:gap-4 @3xl/main:grid-cols-3 @6xl/main:grid-cols-6">
        <Card v-for="t in tiles" :key="t.label" size="sm" class="min-w-0">
          <CardHeader>
            <CardDescription>{{ t.label }}</CardDescription>
            <CardAction><component :is="t.icon" class="size-4 text-muted-foreground" /></CardAction>
          </CardHeader>
          <CardContent>
            <div class="text-2xl font-semibold tracking-tight">{{ t.value }}</div>
            <p class="mt-1 truncate text-xs text-muted-foreground" :title="t.hint">{{ t.hint }}</p>
          </CardContent>
        </Card>
      </div>

      <Card>
        <CardHeader>
          <CardTitle>最近 1 小时</CardTitle>
          <CardDescription>每 {{ data.sample_interval_ms / 1000 }} 秒采样，重启后从头记</CardDescription>
        </CardHeader>
        <CardContent class="grid gap-6 @4xl/main:grid-cols-2">
          <div class="space-y-1">
            <h3 class="text-sm">CPU</h3>
            <OpsTrend label="CPU 占用" :points="cpuPoints" :series="cpuSeries" :max="100" :min-top="5" :format="fmtPercent" :tick="pctTick" :window-ms="windowMs" />
          </div>
          <div class="space-y-1">
            <h3 class="text-sm">进程内存</h3>
            <OpsTrend
              label="进程内存"
              :points="memPoints"
              :series="[{ label: '进程内存', color: 'var(--cat-1)' }]"
              :format="mbText"
              :tick="mbTick"
              :window-ms="windowMs"
            />
          </div>
        </CardContent>
      </Card>

      <!-- 服务、存储、进程、主机：够宽时两列，窄时一列 -->
      <div class="grid gap-6 @4xl/main:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle>服务</CardTitle>
          </CardHeader>
          <CardContent>
            <dl class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
              <dt class="text-muted-foreground">版本</dt>
              <dd>
                {{ data.service.version }}<span v-if="data.service.base_version" class="text-muted-foreground">（在线升级，自带 {{ data.service.base_version }}）</span>
              </dd>
              <dt class="text-muted-foreground">部署方式</dt>
              <dd>{{ deploymentText[data.service.deployment] ?? data.service.deployment }}</dd>
              <dt class="text-muted-foreground">启动时间</dt>
              <dd class="tabular-nums">{{ fmtTime(data.service.started_at) }}</dd>
              <dt class="text-muted-foreground">平台</dt>
              <dd>{{ data.service.os }}/{{ data.service.arch }} · {{ data.service.go_version }}</dd>
              <dt class="text-muted-foreground">进程 ID</dt>
              <dd class="tabular-nums">{{ data.service.pid }}</dd>
              <dt class="text-muted-foreground">监听地址</dt>
              <dd class="break-all">{{ data.service.addrs.join('、') }}</dd>
            </dl>
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle>存储</CardTitle>
            <CardDescription class="break-all">{{ data.service.data_dir }}</CardDescription>
          </CardHeader>
          <CardContent>
            <dl class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm tabular-nums">
              <dt class="text-muted-foreground">磁盘</dt>
              <dd v-if="disk">
                剩余 {{ fmtBytes(disk.avail) }}<span class="text-muted-foreground">，共 {{ fmtBytes(disk.total) }}</span>
                <!-- 已用比例：轨道是同色浅色，颜色随剩余空间变（旁边有数字，不只靠颜色） -->
                <span
                  class="relative mt-1.5 block h-1 overflow-hidden rounded-full"
                  :style="{ background: `color-mix(in oklab, ${disk.color} 22%, transparent)` }"
                  aria-hidden="true"
                >
                  <span class="absolute inset-y-0 left-0 rounded-full" :style="{ width: `${disk.usedPct}%`, background: disk.color }" />
                </span>
              </dd>
              <dd v-else class="text-muted-foreground">不可用</dd>
              <dt class="text-muted-foreground">数据库</dt>
              <dd>{{ fmtBytes(data.storage.db_bytes) }}<span class="text-muted-foreground">（含预写日志）</span></dd>
              <dt class="text-muted-foreground">用量记录</dt>
              <dd>
                {{ fmtNum(data.storage.usage_records) }} 条<span class="text-muted-foreground">，{{
                  data.storage.retention.enabled ? `保留 ${data.storage.retention.days} 天` : '一直保留'
                }}</span>
                <RouterLink :to="{ path: '/settings', query: { tab: 'data' } }" class="ml-2 underline underline-offset-4 hover:text-foreground">设置</RouterLink>
              </dd>
              <template v-if="data.storage.backup_bytes">
                <dt class="text-muted-foreground">升级备份</dt>
                <dd>{{ fmtBytes(data.storage.backup_bytes) }}</dd>
              </template>
              <dt class="text-muted-foreground">加密密钥</dt>
              <dd>
                <template v-if="data.storage.key_file">codex2api.key<span class="text-muted-foreground">，备份时一起保管</span></template>
                <template v-else>来自环境变量</template>
              </dd>
            </dl>
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle>进程</CardTitle>
          </CardHeader>
          <CardContent>
            <dl class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm tabular-nums">
              <dt class="text-muted-foreground">常驻内存</dt>
              <dd>{{ data.metrics.process.rss != null ? fmtBytes(data.metrics.process.rss) : '不可用' }}</dd>
              <dt class="text-muted-foreground">Go 运行时</dt>
              <dd>{{ fmtBytes(data.metrics.process.go_bytes) }}<span class="text-muted-foreground">，其中堆 {{ fmtBytes(data.metrics.process.heap_bytes) }}</span></dd>
              <dt class="text-muted-foreground">协程</dt>
              <dd>{{ fmtNum(data.metrics.process.goroutines) }}</dd>
              <dt class="text-muted-foreground">GC 次数</dt>
              <dd>{{ fmtNum(data.metrics.process.gc_cycles) }}</dd>
              <dt class="text-muted-foreground">打开的文件</dt>
              <dd>
                <template v-if="data.metrics.process.fds != null">
                  {{ fmtNum(data.metrics.process.fds) }}<span v-if="data.metrics.process.fd_limit" class="text-muted-foreground"> / 上限 {{ fmtNum(data.metrics.process.fd_limit) }}</span>
                </template>
                <template v-else>不可用</template>
              </dd>
              <dt class="text-muted-foreground">可用核数</dt>
              <dd>{{ fmtCores(data.metrics.process.cores) }}<span class="text-muted-foreground">（GOMAXPROCS {{ data.service.gomaxprocs }}）</span></dd>
            </dl>
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle>主机</CardTitle>
            <CardDescription v-if="data.service.deployment === 'docker' && data.metrics.host">容器里看到的是宿主机的数字</CardDescription>
          </CardHeader>
          <CardContent>
            <p v-if="!data.metrics.host" class="text-sm text-muted-foreground">{{ data.service.os === 'linux' ? '服务限制了 /proc，读不到主机指标' : '只有 Linux 读得到主机指标' }}</p>
            <dl v-else class="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm tabular-nums">
              <dt class="text-muted-foreground">CPU</dt>
              <dd>{{ data.metrics.host.cpus }} 核<span class="text-muted-foreground">，占用 {{ fmtPercent(data.metrics.host.cpu_percent) }}</span></dd>
              <dt class="text-muted-foreground">平均负载</dt>
              <dd title="最近 1、5、15 分钟">{{ data.metrics.host.load.map((v) => v.toFixed(2)).join(' / ') }}</dd>
              <dt class="text-muted-foreground">内存</dt>
              <dd>可用 {{ fmtBytes(data.metrics.host.mem_available) }}<span class="text-muted-foreground"> / 共 {{ fmtBytes(data.metrics.host.mem_total) }}</span></dd>
              <dt class="text-muted-foreground">Swap</dt>
              <dd v-if="data.metrics.host.swap_total > 0">
                已用 {{ fmtBytes(data.metrics.host.swap_total - data.metrics.host.swap_free) }}<span class="text-muted-foreground"> / 共 {{ fmtBytes(data.metrics.host.swap_total) }}</span>
              </dd>
              <dd v-else class="text-muted-foreground">未启用</dd>
              <template v-if="data.metrics.limits">
                <dt class="text-muted-foreground">内存上限</dt>
                <dd>{{ data.metrics.limits.mem_limit != null ? fmtBytes(data.metrics.limits.mem_limit) : '不限' }}</dd>
                <dt class="text-muted-foreground">CPU 上限</dt>
                <dd>{{ data.metrics.limits.cpu_limit != null ? `${fmtCores(data.metrics.limits.cpu_limit)} 核` : '不限' }}</dd>
              </template>
            </dl>
          </CardContent>
        </Card>
      </div>
    </template>
  </div>
</template>
