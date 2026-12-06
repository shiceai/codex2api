<script setup lang="ts">
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import OpsStatusTab from '@/components/ops/OpsStatusTab.vue'
import OpsTasksTab from '@/components/ops/OpsTasksTab.vue'

// 运维页：状态（体检、服务和存储、指标和趋势）、后台任务。当前标签记在地址的 tab 参数里。
// 每个标签自己取数据、自己在顶栏放刷新按钮（没选中的标签不挂载，不在后台轮询）。
const route = useRoute()
const router = useRouter()
const tabs = ['status', 'tasks']
const tab = computed({
  get: () => (tabs.includes(String(route.query.tab)) ? String(route.query.tab) : 'status'),
  set: (v: string | number) => router.replace({ query: v === 'status' ? {} : { tab: String(v) } }),
})
</script>

<template>
  <Tabs v-model="tab" class="gap-6">
    <TabsList>
      <TabsTrigger value="status">状态</TabsTrigger>
      <TabsTrigger value="tasks">后台任务</TabsTrigger>
    </TabsList>
    <TabsContent value="status"><OpsStatusTab /></TabsContent>
    <TabsContent value="tasks"><OpsTasksTab /></TabsContent>
  </Tabs>
</template>
