<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, errorMessage, type ThinkingView } from '@/api/client'
import { toastError } from '@/lib/toast'
import { Switch } from '@/components/ui/switch'
import LoadError from '@/components/LoadError.vue'
import SettingCard from './SettingCard.vue'
import SettingRow from './SettingRow.vue'

// 设置页"请求处理"标签的思考过程：只有一个开关，切换即保存，默认关（照官方）。
const view = ref<ThinkingView | null>(null)
const loadError = ref('')
const saving = ref(false)

onMounted(async () => {
  try {
    view.value = await api.get<ThinkingView>('/api/admin/settings/thinking')
  } catch (e) {
    loadError.value = errorMessage(e)
  }
})

async function setAlwaysShow(on: boolean) {
  saving.value = true
  try {
    view.value = await api.put<ThinkingView>('/api/admin/settings/thinking', { always_show: on })
  } catch (e) {
    toastError(on ? '开启始终返回思考摘要失败' : '关闭始终返回思考摘要失败', e)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <LoadError v-if="loadError" :message="loadError" />
  <SettingCard v-else-if="view" title="思考过程" description="默认照官方：新模型只回签名，不回思考文字">
    <template #info>
      <p>
        官方 API 在客户端没写 thinking.display 时，Opus 4.7 及以后、Sonnet 5 及以后的模型只返回思考块的签名，不返回思考文字；更早的模型返回思考摘要。客户端写了
        display 就照它。
      </p>
      <p>客户端下一轮回传签名时，网关补回省掉的思考文字交给 Kiro，模型能接着之前的思考。这些文字在内存里保留 1 小时，重启后清空。</p>
      <p>Cherry Studio 这类不会写 display 的客户端想看思考过程时，打开下面的开关。</p>
    </template>
    <SettingRow label="始终返回思考摘要" description="客户端没要时也返回，和官方不同" input-id="thinking-always-show">
      <Switch
        id="thinking-always-show"
        :model-value="view.settings.always_show"
        :disabled="saving"
        @update:model-value="setAlwaysShow(Boolean($event))"
      />
    </SettingRow>
  </SettingCard>
</template>
