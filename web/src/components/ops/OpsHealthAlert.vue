<script setup lang="ts">
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { CircleX, TriangleAlert } from '@lucide/vue'
import { api, type OpsCheck, type OpsChecksView } from '@/api/client'
import { checkLabel, problems } from '@/lib/ops'
import { useAutoRefresh } from '@/lib/refresh'
import { Alert, AlertAction, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'

// 概览顶部的体检提示：有警告或错误时出现，写出第一项，点"查看"到运维页（手机上没有运维的菜单，从这里进）。
// 号池暂停另有提示（PoolPauseAlert），这里不重复。每分钟刷新一次；取不到时不提示，不打断概览。
const checks = ref<OpsCheck[]>([])
async function load(): Promise<boolean> {
  try {
    checks.value = (await api.get<OpsChecksView>('/api/admin/ops/checks')).checks
    return true
  } catch {
    return false
  }
}
useAutoRefresh(load, 60_000)

const list = computed(() => problems(checks.value).filter((c) => c.id !== 'pool_pause'))
const first = computed(() => list.value[0])
const isError = computed(() => first.value?.level === 'error')
</script>

<template>
  <Alert
    v-if="first"
    :variant="isError ? 'destructive' : 'default'"
    :class="[
      'has-data-[slot=alert-action]:pr-4 @xl/main:has-data-[slot=alert-action]:pr-24',
      !isError &&
        'border-amber-300 bg-amber-50 text-amber-950 dark:border-amber-500/30 dark:bg-[color-mix(in_oklab,var(--color-amber-500)_12%,var(--background))] dark:text-amber-50',
    ]"
  >
    <CircleX v-if="isError" />
    <TriangleAlert v-else class="text-amber-600 dark:text-amber-400" />
    <AlertTitle>体检发现 {{ list.length }} 个问题</AlertTitle>
    <AlertDescription :class="!isError && 'text-amber-900/80 dark:text-amber-50/80'">
      {{ checkLabel(first) }}：{{ first.detail }}<template v-if="list.length > 1">；另有 {{ list.length - 1 }} 项</template>
    </AlertDescription>
    <AlertAction class="static col-start-2 mt-2 justify-self-start @xl/main:absolute @xl/main:mt-0">
      <Button variant="outline" size="sm" as-child><RouterLink to="/ops">查看</RouterLink></Button>
    </AlertAction>
  </Alert>
</template>
