<!-- 标志：花括号 { } 代表 API，中间的 >_ 是终端提示符，代表 Codex。底色用 Codex 的品牌渐变（上淡紫 #B1A7FF、中 #7A9DFF、
     下深蓝 #3941FF），浅色、深色主题共用，白色线条，不随主题的 primary 反色；圆角方块和白色线条与 AGY2API、Kiro2API 的标志
     成系列。同一图形的静态版本是 public/favicon.svg 和 docs/assets/logo.svg，改图形时几处一起改（PNG 图标用同样的图形
     重新渲染）。 -->
<script setup lang="ts">
import { useId } from 'vue'

// 渐变的 id 每个实例各取一个：同一页面上有多个标志时，引用到隐藏起来的那个会画不出底色。
const gradient = useId()
</script>

<template>
  <svg viewBox="0 0 32 32" aria-hidden="true">
    <defs>
      <linearGradient :id="gradient" gradientUnits="userSpaceOnUse" x1="0" y1="0" x2="0" y2="32">
        <stop stop-color="#B1A7FF" />
        <stop offset=".5" stop-color="#7A9DFF" />
        <stop offset="1" stop-color="#3941FF" />
      </linearGradient>
    </defs>
    <rect width="32" height="32" rx="8" :fill="`url(#${gradient})`" />
    <path
      d="M10 8a2 2 0 0 0-2 2v4a2 2 0 0 1-2 2 2 2 0 0 1 2 2v4a2 2 0 0 0 2 2M22 8a2 2 0 0 1 2 2v4a2 2 0 0 0 2 2 2 2 0 0 0-2 2v4a2 2 0 0 1-2 2M11.5 12l4 4-4 4M17.5 20h3"
      fill="none"
      stroke-width="2.4"
      stroke-linecap="round"
      stroke-linejoin="round"
      class="stroke-white"
    />
  </svg>
</template>
