<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { Play, RefreshCw, Settings2 } from '@lucide/vue'
import { api, errorMessage, type OpsTask, type OpsTasksView } from '@/api/client'
import { opsTasks } from '@/lib/ops'
import { useAutoRefresh } from '@/lib/refresh'
import { toastError } from '@/lib/toast'
import { fmtAgo, fmtDuration, fmtNum, fmtShortTime, fmtSpan, fmtTime } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import DotBadge from '@/components/DotBadge.vue'
import IconAction from '@/components/IconAction.vue'
import LoadError from '@/components/LoadError.vue'
import PageActions from '@/components/PageActions.vue'

// 运维页"后台任务"：各后台任务最近一次运行的结果、下次检查的时间。只在内存里记，重启后从头记
// （用量清理、价格同步从库里读回上一次的结果）。价格同步、新版本检查、官方版本检查可以立即运行。
const router = useRouter()
const tasks = ref<OpsTask[]>([])
const loaded = ref(false)
const error = ref('')
const running = ref('')

async function load(): Promise<boolean> {
  try {
    tasks.value = (await api.get<OpsTasksView>('/api/admin/ops/tasks')).tasks
    loaded.value = true
    error.value = ''
    return true
  } catch (e) {
    error.value = errorMessage(e)
    return false
  }
}
const { refreshing, updatedAt, refresh } = useAutoRefresh(load, 15_000)

const label = (t: OpsTask) => opsTasks[t.name]?.label ?? t.name
const description = (t: OpsTask) => {
  const d = opsTasks[t.name]?.description ?? ''
  return t.interval_ms ? `${d}，每 ${fmtSpan(t.interval_ms)}` : d
}

type Tone = 'success' | 'warning' | 'danger' | 'info' | 'muted'
function status(t: OpsTask): { tone: Tone; text: string } {
  if (t.running) return { tone: 'info', text: '运行中' }
  if (t.disabled) return { tone: 'muted', text: '停用' }
  if (!t.last_at) return { tone: 'muted', text: '还没运行' }
  if (t.last_error) return { tone: 'danger', text: t.streak > 1 ? `连续失败 ${t.streak} 次` : '失败' }
  return { tone: 'success', text: '正常' }
}
// 结果说明：停用的原因、失败的原因或结果。
function result(t: OpsTask): { text: string; error: boolean } {
  if (t.disabled) return { text: t.disabled, error: false }
  if (t.last_error) return { text: t.last_error, error: true }
  return { text: t.last_note ?? '', error: false }
}
const lastText = (t: OpsTask) => (t.last_at ? fmtAgo(t.last_at) : '—')
const lastTitle = (t: OpsTask) => {
  if (!t.last_at) return undefined
  const parts = [fmtTime(t.last_at)]
  if (t.last_duration_ms) parts.push(`用时 ${fmtDuration(t.last_duration_ms)}`)
  if (t.runs) parts.push(`启动以来运行 ${fmtNum(t.runs)} 次，失败 ${fmtNum(t.failures)} 次`)
  return parts.join('，')
}
const nextText = (t: OpsTask) => (t.disabled || !t.next_at ? '—' : t.next_at <= Date.now() ? '即将' : fmtShortTime(t.next_at))

async function run(t: OpsTask) {
  running.value = t.name
  try {
    tasks.value = (await api.post<OpsTasksView>(`/api/admin/ops/tasks/${t.name}/run`)).tasks
  } catch (e) {
    toastError(`运行${label(t)}失败`, e)
  } finally {
    running.value = ''
  }
}
const settingsOf = (t: OpsTask) => opsTasks[t.name]?.to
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

    <Card v-if="loaded" class="py-0">
      <CardContent class="px-0">
        <!-- 窄：卡片列表；宽：表格 -->
        <div class="divide-y @3xl/main:hidden">
          <div v-for="t in tasks" :key="t.name" class="flex items-start gap-3 px-4 py-3">
            <div class="min-w-0 flex-1 space-y-1 text-sm">
              <div class="flex flex-wrap items-center gap-2">
                {{ label(t) }}
                <DotBadge :tone="status(t).tone">{{ status(t).text }}</DotBadge>
              </div>
              <div class="text-xs text-muted-foreground">{{ description(t) }}</div>
              <div v-if="result(t).text" :class="['text-xs break-words', result(t).error ? 'text-destructive' : 'text-muted-foreground']">
                {{ result(t).text }}
              </div>
              <div class="text-xs text-muted-foreground tabular-nums">上次 {{ lastText(t) }} · 下次检查 {{ nextText(t) }}</div>
            </div>
            <div class="-mr-1 flex shrink-0">
              <IconAction v-if="t.can_run" label="立即运行" :disabled="!!running || t.running" @click="run(t)"><Play /></IconAction>
              <IconAction v-if="settingsOf(t)" label="相关设置" @click="router.push(settingsOf(t)!)"><Settings2 /></IconAction>
            </div>
          </div>
        </div>

        <div class="hidden @3xl/main:block">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead class="w-full pl-6">任务</TableHead>
                <TableHead>状态</TableHead>
                <TableHead>上次运行</TableHead>
                <TableHead>下次检查</TableHead>
                <TableHead class="px-6 text-center">操作</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              <TableRow v-for="t in tasks" :key="t.name">
                <TableCell class="pl-6 whitespace-normal">
                  <div>{{ label(t) }}</div>
                  <div class="text-xs text-muted-foreground">{{ description(t) }}</div>
                  <div v-if="result(t).text" :class="['mt-0.5 text-xs break-words', result(t).error ? 'text-destructive' : 'text-muted-foreground']">
                    {{ result(t).text }}
                  </div>
                </TableCell>
                <TableCell class="align-top"><DotBadge :tone="status(t).tone" class="whitespace-nowrap">{{ status(t).text }}</DotBadge></TableCell>
                <TableCell class="align-top whitespace-nowrap tabular-nums" :title="lastTitle(t)">{{ lastText(t) }}</TableCell>
                <TableCell class="align-top whitespace-nowrap text-muted-foreground tabular-nums">{{ nextText(t) }}</TableCell>
                <TableCell class="px-6 align-top">
                  <div class="flex justify-center gap-0.5">
                    <IconAction v-if="t.can_run" label="立即运行" :disabled="!!running || t.running" @click="run(t)"><Play /></IconAction>
                    <IconAction v-if="settingsOf(t)" label="相关设置" @click="router.push(settingsOf(t)!)"><Settings2 /></IconAction>
                  </div>
                </TableCell>
              </TableRow>
            </TableBody>
          </Table>
        </div>
      </CardContent>
    </Card>
  </div>
</template>
