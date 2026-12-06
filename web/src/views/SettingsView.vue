<script setup lang="ts">
import { computed, nextTick, onMounted, useTemplateRef, watch } from 'vue'
import { RouterLink, onBeforeRouteLeave, onBeforeRouteUpdate, useRoute, useRouter } from 'vue-router'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import ModelAliasSettings from '@/components/settings/ModelAliasSettings.vue'
import RequestHandlingSettings from '@/components/settings/RequestHandlingSettings.vue'
import SchedulingSettings from '@/components/settings/SchedulingSettings.vue'
import WarmupSettings from '@/components/settings/WarmupSettings.vue'
import PriceSettings from '@/components/settings/PriceSettings.vue'
import DataSettings from '@/components/settings/DataSettings.vue'
import NotifySettings from '@/components/settings/NotifySettings.vue'
import { appName } from '@/lib/brand'
import { useLeaveConfirm } from '@/lib/unsaved'
import { openVersionDialog, useVersion } from '@/lib/version'

// 当前标签记在地址的 tab 参数里，刷新、分享链接都停在同一个标签。
const route = useRoute()
const router = useRouter()
const tabs = ['aliases', 'request', 'scheduling', 'warmup', 'prices', 'data', 'notify']
const tab = computed({
  get: () => (tabs.includes(String(route.query.tab)) ? String(route.query.tab) : 'aliases'),
  set: (v: string | number) => router.replace({ query: v === 'aliases' ? {} : { tab: String(v) } }),
})

// 当前标签有未保存的修改时（各标签页的修改栏登记，见 lib/unsaved.ts）：切换标签（含浏览器前进后退，都是改地址里的
// tab）和离开设置页前先确认，选"留下继续编辑"就不跳。
const leaveConfirm = useLeaveConfirm()
onBeforeRouteUpdate((to, from) => (to.query.tab === from.query.tab ? true : leaveConfirm()))
onBeforeRouteLeave(() => leaveConfirm())

// 手机上标签栏横向滑动：打开或切到某个标签时把它滚进可见范围（链接直接打开靠后的标签时，它可能在屏幕外）。
const tabBar = useTemplateRef<HTMLElement>('tabBar')
function revealActiveTab() {
  nextTick(() => tabBar.value?.querySelector('[role="tab"][data-state="active"]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' }))
}
onMounted(revealActiveTab)
watch(tab, revealActiveTab)

// 手机上没有侧边栏，版本号和运维页的入口放在设置页最底部。
const version = useVersion()
</script>

<template>
  <!-- 设置页和其它页一样铺满内容区：设置卡片（SettingCard）够宽时排成两列（SettingGrid），大块内容占满整行；
       说明只留一句，背景原理收进卡片标题旁的 ⓘ。每个标签各自保存 -->
  <Tabs v-model="tab" class="gap-6">
    <!-- 标签在手机上放不下：标签栏自己横向滑动（贴到屏幕边缘、不显示滚动条），不把整页撑宽 -->
    <div ref="tabBar" class="-mx-4 scroll-px-4 overflow-x-auto px-4 [scrollbar-width:none] lg:mx-0 lg:px-0 [&::-webkit-scrollbar]:hidden">
      <TabsList>
        <TabsTrigger value="aliases">模型</TabsTrigger>
        <TabsTrigger value="request">请求处理</TabsTrigger>
        <TabsTrigger value="scheduling">账号调度</TabsTrigger>
        <TabsTrigger value="warmup">预热节奏</TabsTrigger>
        <TabsTrigger value="prices">价格</TabsTrigger>
        <TabsTrigger value="data">数据</TabsTrigger>
        <TabsTrigger value="notify">通知</TabsTrigger>
      </TabsList>
    </div>
    <TabsContent value="aliases"><ModelAliasSettings /></TabsContent>
    <TabsContent value="request"><RequestHandlingSettings /></TabsContent>
    <TabsContent value="scheduling"><SchedulingSettings /></TabsContent>
    <TabsContent value="warmup"><WarmupSettings /></TabsContent>
    <TabsContent value="prices"><PriceSettings /></TabsContent>
    <TabsContent value="data"><DataSettings /></TabsContent>
    <TabsContent value="notify"><NotifySettings /></TabsContent>
    <!-- 手机上没有侧边栏：版本号放在这里（桌面在侧边栏顶部、名称下面），点开版本弹窗；旁边是运维页的入口（底栏放不下） -->
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2 text-xs text-muted-foreground md:hidden">
      <button
        v-if="version"
        type="button"
        class="rounded-sm text-left underline-offset-4 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring/50"
        @click="openVersionDialog"
      >
        {{ appName }} {{ version.version }}<span v-if="version.update" class="text-emerald-700 dark:text-emerald-400"> · 有新版本 {{ version.update }}</span>
      </button>
      <RouterLink to="/ops" class="rounded-sm underline-offset-4 outline-none hover:underline focus-visible:ring-2 focus-visible:ring-ring/50">运维</RouterLink>
    </div>
  </Tabs>
</template>
