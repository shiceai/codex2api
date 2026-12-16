<script setup lang="ts">
import { computed } from 'vue'
import { LoaderCircle } from '@lucide/vue'
import type { QuizJob } from '@/api/client'
import { reasoningText } from '@/lib/usage'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'

// 进行中的降智检测：顶栏的进度按钮（转圈和"已答 / 总数"，手机上只有数字），点开看各结果的数量、正在答和排队的账号数，
// 可以停止（不再出新题，正在答的答完）。
const props = defineProps<{ job: QuizJob; stopping: boolean }>()
defineEmits<{ stop: [] }>()

const done = computed(() => props.job.correct + props.job.wrong + props.job.failed + props.job.skipped)
</script>

<template>
  <Popover>
    <PopoverTrigger as-child>
      <Button variant="outline" size="sm" class="tabular-nums max-sm:px-2">
        <LoaderCircle class="animate-spin" /><span class="max-sm:hidden">检测中 </span>{{ done }}/{{ job.total }}
      </Button>
    </PopoverTrigger>
    <PopoverContent align="end" class="w-72 space-y-3 text-sm">
      <div>
        <p class="font-semibold">降智检测</p>
        <p class="text-xs text-muted-foreground">{{ job.model }}<template v-if="job.effort"> · {{ reasoningText(job.effort) }}</template></p>
      </div>
      <dl class="grid grid-cols-4 gap-2 text-center tabular-nums">
        <div><dt class="text-xs text-muted-foreground">答对</dt><dd>{{ job.correct }}</dd></div>
        <div><dt class="text-xs text-muted-foreground">答错</dt><dd :class="job.wrong > 0 && 'text-red-600 dark:text-red-400'">{{ job.wrong }}</dd></div>
        <div><dt class="text-xs text-muted-foreground">失败</dt><dd>{{ job.failed }}</dd></div>
        <div><dt class="text-xs text-muted-foreground">跳过</dt><dd>{{ job.skipped }}</dd></div>
      </dl>
      <p class="text-xs text-muted-foreground">
        正在答 {{ job.running.length }} 个账号，排队 {{ job.queued.length }} 个<template v-if="job.skipped_accounts?.length">；未检测 {{ job.skipped_accounts.length }} 个</template>
      </p>
      <p v-if="job.stopping" class="text-xs text-muted-foreground">正在停止，等进行中的题答完</p>
      <Button v-else variant="outline" size="sm" class="w-full" :disabled="stopping" @click="$emit('stop')">停止</Button>
    </PopoverContent>
  </Popover>
</template>
