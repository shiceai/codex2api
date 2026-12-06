<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { api, type Account, type Tier, type WarmupState } from '@/api/client'
import { tierLabel } from '@/lib/plan'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'

// 账号的并发上限：触发按钮显示"进行中 / 上限"（各处写法不同，用默认插槽传入；悬停出浅灰底），点击弹出小面板（shadcn Popover），
// 先写现状（进行中几个、上限、预热中压低到多少或跟随套餐默认），下面填 1～64 保存，留空跟随账号套餐档次的默认值
// （设置 → 账号调度）。
// 账号列表的并发列、手机卡片、账号详情共用。
const props = defineProps<{
  account: Account
  inFlight: number
  // limit 是此刻生效的上限（预热中是压低后的），defaultConcurrency 是账号套餐档次（tier）的默认上限。
  limit: number
  defaultConcurrency: number
  tier?: Tier
  warmup?: WarmupState
}>()
// 跟随的默认值写成"Pro 默认"这类，认不出档次的按 Pro。
const followText = computed(() => `${tierLabel(props.tier)} 默认`)
// class 等属性落到触发按钮上（Popover 根不渲染元素）。
defineOptions({ inheritAttrs: false })
const emit = defineEmits<{ changed: [] }>()

const open = ref(false)
const input = ref('')
const error = ref('')
const saving = ref(false)
watch(open, (o) => {
  if (!o) return
  input.value = props.account.max_concurrency ? String(props.account.max_concurrency) : ''
  error.value = ''
  nextTick(() => document.getElementById(`concurrency-${props.account.id}`)?.focus())
})

async function save() {
  const raw = String(input.value).trim()
  const n = raw === '' ? 0 : Number(raw)
  if (!Number.isInteger(n) || n < 0 || n > 64) {
    error.value = `填 1～64 的整数，留空跟随 ${followText.value}`
    return
  }
  if (n === (props.account.max_concurrency || 0)) {
    open.value = false
    return
  }
  saving.value = true
  try {
    await api.put(`/api/admin/accounts/${props.account.id}/settings`, { max_concurrency: n })
    open.value = false
    emit('changed')
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <Popover v-model:open="open">
    <PopoverTrigger as-child>
      <button
        v-bind="$attrs"
        type="button"
        class="inline-flex max-w-full cursor-pointer items-center rounded-md px-1.5 py-0.5 tabular-nums outline-none hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50"
        :aria-label="`修改并发上限：进行中 ${inFlight}，上限 ${limit}`"
      >
        <slot>
          <span :class="inFlight ? undefined : 'text-muted-foreground'">{{ inFlight }}</span>
          <span class="text-muted-foreground">&nbsp;/&nbsp;{{ limit }}</span>
        </slot>
      </button>
    </PopoverTrigger>
    <PopoverContent align="start" class="w-64 gap-3">
      <div class="space-y-1">
        <p class="font-semibold">并发上限</p>
        <p class="text-xs text-muted-foreground">
          进行中 {{ inFlight }} 个<template v-if="warmup">，新号预热中暂时压低到 {{ warmup.limit }}，正常 {{ warmup.normal }}</template
          ><template v-else-if="!account.max_concurrency">，跟随 {{ followText }} {{ defaultConcurrency }}</template
          ><template v-else>，上限 {{ limit }}</template>
        </p>
      </div>
      <!-- novalidate：超出 1～64 时显示下面的说明，不弹浏览器自带的校验气泡 -->
      <form class="space-y-1.5" novalidate @submit.prevent="save">
        <div class="flex gap-2">
          <Input
            :id="`concurrency-${account.id}`"
            v-model="input"
            type="number"
            inputmode="numeric"
            min="1"
            max="64"
            step="1"
            aria-label="并发上限"
            :placeholder="`跟随 ${followText}（${defaultConcurrency}）`"
            class="h-8"
          />
          <Button type="submit" size="sm" :disabled="saving">保存</Button>
        </div>
        <p v-if="error" class="text-xs text-destructive">{{ error }}</p>
        <p v-else class="text-xs text-muted-foreground">1～64，留空跟随 {{ followText }}</p>
      </form>
    </PopoverContent>
  </Popover>
</template>
