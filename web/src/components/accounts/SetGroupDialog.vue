<script setup lang="ts">
import { ref, watch } from 'vue'
import { api, type AccountGroup } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import BaseDialog from '@/components/BaseDialog.vue'

// 批量把选中的账号分进一个分组，或移出分组（未分组）。没有分组时提示先新建。
const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ ids: number[]; groups: AccountGroup[] }>()
const emit = defineEmits<{ done: []; manage: [] }>()

// choice 是 Select 的值：分组 ID 的字符串，'0' 是未分组。
const choice = ref('0')
const busy = ref(false)
const error = ref('')
watch(open, (o) => {
  if (!o) return
  choice.value = props.groups.length ? String(props.groups[0].id) : '0'
  error.value = ''
})

async function submit() {
  busy.value = true
  error.value = ''
  try {
    await api.post('/api/admin/accounts/batch', { action: 'set_group', ids: props.ids, group_id: Number(choice.value) })
    emit('done')
    open.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}
// 还没有分组：关掉这个弹窗，打开分组管理新建。
function manage() {
  open.value = false
  emit('manage')
}
</script>

<template>
  <BaseDialog v-model:open="open" :title="`给 ${ids.length} 个账号设置分组`" description="选了可用分组的 Key 只用对应分组的账号。">
    <div v-if="groups.length" class="grid min-w-0 gap-2">
      <Label for="set-group">分组</Label>
      <Select v-model="choice">
        <SelectTrigger id="set-group" class="w-full"><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem v-for="g in groups" :key="g.id" :value="String(g.id)">{{ g.name }}</SelectItem>
          <SelectItem value="0">未分组</SelectItem>
        </SelectContent>
      </Select>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    </div>
    <p v-else class="text-sm text-muted-foreground">还没有分组，先新建一个。</p>
    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button v-if="groups.length" :disabled="busy" @click="submit">确定</Button>
      <Button v-else @click="manage">新建分组</Button>
    </template>
  </BaseDialog>
</template>
