<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ArrowRight } from '@lucide/vue'
import { api, type Proxy } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import BaseDialog from '@/components/BaseDialog.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'

// 批量重命名选中的代理：递增编号（前缀加编号，按列表顺序）或全部改成相同名称。新名称在这里算好再提交，
// 预览和结果一致；名称可以重复（选代理时名称后面带出口，分得清）。
const open = defineModel<boolean>('open', { required: true })
// proxies 是选中的代理，按列表顺序。
const props = defineProps<{ proxies: Proxy[] }>()
const emit = defineEmits<{ saved: [list: Proxy[]] }>()

// 名称最多的字数，和后端一致（按字算，不按字节）。
const nameMax = 64

type Mode = 'number' | 'same'
const modes: { value: Mode; label: string }[] = [
  { value: 'number', label: '递增编号' },
  { value: 'same', label: '相同名称' },
]
const mode = ref<Mode>('number')
const prefix = ref('')
const start = ref('1')
const name = ref('')
const busy = ref(false)
const error = ref('')
watch(open, (o) => {
  if (!o) return
  mode.value = 'number'
  prefix.value = ''
  start.value = '1'
  name.value = ''
  error.value = ''
})

// 编号从起始编号起逐个加一，位数不够时按起始编号的写法补零（写 01 就是两位）。
const startValid = computed(() => /^\d{1,6}$/.test(start.value.trim()))
const newNames = computed(() => {
  if (mode.value === 'same') return props.proxies.map(() => name.value.trim())
  const s = start.value.trim()
  if (!startValid.value) return []
  return props.proxies.map((_, i) => `${prefix.value}${String(Number(s) + i).padStart(s.length, '0')}`.trim())
})
const chars = (s: string) => [...s].length
// problem 是不能提交的原因；ready 为假时按钮不可点（还没填完的不算错，不提示）。
const problem = computed(() => {
  if (mode.value === 'number' && start.value.trim() && !startValid.value) return '起始编号只能是数字'
  const long = newNames.value.find((n) => chars(n) > nameMax)
  return long ? `名称最多 ${nameMax} 个字：${long}` : ''
})
const ready = computed(() => !problem.value && newNames.value.length > 0 && newNames.value.every((n) => n))

async function submit() {
  if (!ready.value || busy.value) return
  busy.value = true
  error.value = ''
  try {
    const items = props.proxies.map((p, i) => ({ id: p.id, name: newNames.value[i] }))
    const res = await api.post<{ proxies: Proxy[] }>('/api/admin/proxies/rename', { items })
    emit('saved', res.proxies ?? [])
    open.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog v-model:open="open" :title="`重命名 ${proxies.length} 个代理`">
    <form class="grid min-w-0 gap-4" @submit.prevent="submit">
      <SegmentedControl v-model="mode" :options="modes" label="方式" hide-label />
      <template v-if="mode === 'number'">
        <div class="grid grid-cols-[minmax(0,1fr)_7rem] items-start gap-3">
          <div class="grid gap-2">
            <Label for="proxy-rename-prefix">前缀</Label>
            <Input id="proxy-rename-prefix" v-model="prefix" :maxlength="nameMax" placeholder="如 美国-" />
          </div>
          <div class="grid gap-2">
            <Label for="proxy-rename-start">起始编号</Label>
            <Input id="proxy-rename-start" v-model="start" inputmode="numeric" maxlength="6" class="tabular-nums" />
          </div>
        </div>
        <p class="-mt-2 text-xs text-muted-foreground">起始编号写 01 会补零成两位。</p>
        <!-- 预览：原名 → 新名，按列表顺序；代理多时弹窗正文滚动 -->
        <div v-if="newNames.length" class="grid gap-2">
          <span class="text-sm text-muted-foreground">预览</span>
          <ul class="divide-y rounded-md border text-sm">
            <li v-for="(p, i) in proxies" :key="p.id" class="grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] items-center gap-2 px-3 py-1.5">
              <span class="truncate text-muted-foreground" :title="p.name">{{ p.name }}</span>
              <ArrowRight class="size-3.5 text-muted-foreground" />
              <span class="truncate" :title="newNames[i]">{{ newNames[i] }}</span>
            </li>
          </ul>
        </div>
      </template>
      <div v-else class="grid gap-2">
        <Label for="proxy-rename-name">名称</Label>
        <Input id="proxy-rename-name" v-model="name" :maxlength="nameMax" placeholder="如 美国" />
      </div>
      <p v-if="problem || error" class="text-sm text-destructive">{{ problem || error }}</p>
      <button type="submit" class="hidden" />
    </form>
    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button :disabled="busy || !ready" @click="submit">重命名</Button>
    </template>
  </BaseDialog>
</template>
