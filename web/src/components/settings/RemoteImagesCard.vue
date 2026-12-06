<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { api, errorMessage, type RequestHandlingResponse } from '@/api/client'
import { toastError } from '@/lib/toast'
import { Switch } from '@/components/ui/switch'
import LoadError from '@/components/LoadError.vue'
import SettingCard from './SettingCard.vue'
import SettingRow from './SettingRow.vue'

// 设置页"请求处理"标签的远程图片：只有一个开关，切换即保存，默认关。
const view = ref<RequestHandlingResponse | null>(null)
const loadError = ref('')
const saving = ref(false)

onMounted(async () => {
  try {
    view.value = await api.get<RequestHandlingResponse>('/api/admin/settings/request-handling')
  } catch (e) {
    loadError.value = errorMessage(e)
  }
})

async function setEnabled(on: boolean) {
  saving.value = true
  try {
    view.value = await api.put<RequestHandlingResponse>('/api/admin/settings/request-handling', { remote_images_enabled: on })
  } catch (e) {
    toastError(on ? '开启远程图片内联失败' : '关闭远程图片内联失败', e)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <LoadError v-if="loadError" :message="loadError" />
  <SettingCard v-else-if="view" title="远程图片" description="默认把图片地址换成一句说明，模型看不到图">
    <template #info>
      <p>
        客户端发图片地址（Anthropic 的 url 来源，OpenAI 的 image_url、input_image）时，Kiro 不收地址，只收图片数据。打开后由网关先下载，
        再连同请求发给 Kiro。
      </p>
      <p>只连公网地址：内网、本机、云服务器元数据地址都拒绝，跳转后的地址也检查；只用 80、443 端口，直接连，不走账号绑定的代理。</p>
      <p>
        一次请求最多 8 张（同一地址算一张）、合计 10 MiB、20 秒内下完，只收 JPEG、PNG、GIF、WebP。下载失败时整个请求返回 400，错误里不带地址，
        用量里记为"图片链接处理失败"。对话历史里的图片地址每次请求都重新下载。
      </p>
    </template>
    <SettingRow label="内联远程图片" description="服务器会按链接对外下载图片" input-id="remote-images">
      <Switch
        id="remote-images"
        :model-value="view.settings.remote_images_enabled"
        :disabled="saving"
        @update:model-value="setEnabled(Boolean($event))"
      />
    </SettingRow>
  </SettingCard>
</template>
