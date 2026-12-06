<script setup lang="ts">
import { Input } from '@/components/ui/input'

// 带单位的数字输入框。清空时值为 NaN，交给表单校验提示。step 默认 1（整数）；允许小数时传 step（如 0.01），用小数键盘。
const model = defineModel<number>({ required: true })
const props = withDefaults(defineProps<{ unit: string; min?: number; max?: number; step?: number; id?: string; disabled?: boolean; label?: string }>(), {
  step: 1,
})

function onInput(v: string | number) {
  model.value = v === '' ? NaN : Number(v)
}
</script>

<template>
  <div class="flex items-center gap-2">
    <Input
      :id="id"
      :model-value="Number.isNaN(model) ? '' : model"
      type="number"
      :inputmode="Number.isInteger(props.step) ? 'numeric' : 'decimal'"
      :step="props.step"
      :min="min"
      :max="max"
      :disabled="disabled"
      :aria-label="label"
      class="h-8 w-20 text-right tabular-nums"
      @update:model-value="onInput"
    />
    <span v-if="unit" class="min-w-8 text-sm text-muted-foreground">{{ unit }}</span>
  </div>
</template>
