<script lang="ts" setup>
import type { ToasterProps } from 'vue-sonner'

import {
  CircleCheckIcon,
  InfoIcon,
  Loader2Icon,
  OctagonXIcon,
  TriangleAlertIcon,
  XIcon,
} from '@lucide/vue'
import { reactiveOmit } from '@vueuse/core'
import { cn } from 'cn'
import { Toaster as Sonner } from 'vue-sonner'
// vue-sonner 2 不再自动注入样式。
import 'vue-sonner/style.css'

const props = defineProps<ToasterProps>()
const delegatedProps = reactiveOmit(props, 'class', 'toastOptions')
</script>

<!-- vue-sonner 的样式不在 cascade layer 里，会盖过 Tailwind 工具类，覆盖项都加 !：
     字体跟随全站 Inter；字重只用 400 和 600（标题 600，按钮 400）。 -->
<template>
  <Sonner
    :class="cn('toaster group font-sans!', props.class)"
    :style="{
      '--normal-bg': 'var(--popover)',
      '--normal-text': 'var(--popover-foreground)',
      '--normal-border': 'var(--border)',
      '--border-radius': 'var(--radius)',
      // 关闭按钮悬停的底色（主题色是 oklch，不能再套 hsl()）
      '--gray2': 'var(--accent)',
      '--gray3': 'var(--border)',
      '--gray4': 'var(--border)',
      '--gray5': 'var(--border)',
      '--gray12': 'var(--popover-foreground)',
    }"
    :toast-options="props.toastOptions ?? {
      classes: {
        toast: 'rounded-2xl',
        title: 'font-semibold!',
        description: 'text-muted-foreground!',
        actionButton: 'font-normal!',
      },
    }"
    v-bind="delegatedProps"
  >
    <template #success-icon>
      <CircleCheckIcon class="size-4" />
    </template>
    <template #info-icon>
      <InfoIcon class="size-4" />
    </template>
    <template #warning-icon>
      <TriangleAlertIcon class="size-4" />
    </template>
    <template #error-icon>
      <OctagonXIcon class="size-4" />
    </template>
    <template #loading-icon>
      <div>
        <Loader2Icon class="size-4 animate-spin" />
      </div>
    </template>
    <!-- 关闭按钮是 20px 的圆钮，图标 12px 才不顶边 -->
    <template #close-icon>
      <XIcon class="size-3" />
    </template>
  </Sonner>
</template>
