<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { api, type Account } from '@/api/client'
import { allTags, tagDelimiter, tagMaxLength } from '@/lib/groups'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import BaseDialog from '@/components/BaseDialog.vue'
import SegmentedControl from '@/components/SegmentedControl.vue'
import SuggestTagsInput from '@/components/SuggestTagsInput.vue'

// 批量给选中的账号加标签或去标签。加的时候联想所有账号上的标签，去的时候联想选中账号上有的标签。
const open = defineModel<boolean>('open', { required: true })
// accounts 是全部账号（联想用），ids 是选中的账号。
const props = defineProps<{ ids: number[]; accounts: Account[] }>()
const emit = defineEmits<{ done: [] }>()

type Mode = 'add' | 'remove'
const modes: { value: Mode; label: string }[] = [
  { value: 'add', label: '添加' },
  { value: 'remove', label: '移除' },
]
const mode = ref<Mode>('add')
const tags = ref<string[]>([])
const busy = ref(false)
const error = ref('')
watch(open, (o) => {
  if (!o) return
  mode.value = 'add'
  tags.value = []
  error.value = ''
})

const suggestions = computed(() =>
  mode.value === 'add' ? allTags(props.accounts) : allTags(props.accounts.filter((a) => props.ids.includes(a.id))),
)

async function submit() {
  if (!tags.value.length) {
    error.value = '请填写标签'
    return
  }
  busy.value = true
  error.value = ''
  try {
    await api.post('/api/admin/accounts/batch', { action: mode.value === 'add' ? 'add_tags' : 'remove_tags', ids: props.ids, tags: tags.value })
    emit('done')
    open.value = false
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <BaseDialog v-model:open="open" :title="`给 ${ids.length} 个账号编辑标签`" description="标签只用来筛选和备注，不影响调度。">
    <div class="grid min-w-0 gap-4">
      <SegmentedControl v-model="mode" :options="modes" label="操作" hide-label />
      <div class="grid gap-2">
        <Label for="batch-tags">标签</Label>
        <SuggestTagsInput
          id="batch-tags"
          v-model="tags"
          :suggestions="suggestions"
          :delimiter="tagDelimiter"
          :maxlength="tagMaxLength"
          placeholder="输入后回车"
        />
        <p class="text-xs text-muted-foreground">
          {{ mode === 'add' ? '已有的标签不重复加；每个账号最多 10 个。' : '没有这些标签的账号不受影响。' }}
        </p>
      </div>
      <p v-if="error" class="text-sm text-destructive">{{ error }}</p>
    </div>
    <template #footer>
      <Button variant="outline" @click="open = false">取消</Button>
      <Button :disabled="busy" @click="submit">{{ mode === 'add' ? '添加' : '移除' }}</Button>
    </template>
  </BaseDialog>
</template>
