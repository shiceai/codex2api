<script setup lang="ts">
import SettingGrid from './SettingGrid.vue'
import RemoteImagesCard from './RemoteImagesCard.vue'
import ThinkingCard from './ThinkingCard.vue'
</script>

<!-- 设置页"请求处理"标签：远程图片、思考过程。两张卡片各只有一个开关，切换即保存，没有保存栏 -->
<template>
  <SettingGrid>
    <RemoteImagesCard />
    <ThinkingCard />
  </SettingGrid>
</template>
