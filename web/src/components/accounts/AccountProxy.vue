<script setup lang="ts">
import { computed } from 'vue'
import type { Account } from '@/api/client'
import { regionText } from '@/lib/proxy'
import { fmtShortTime } from '@/lib/utils'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import DotBadge from '@/components/DotBadge.vue'

// 账号绑定的代理：显示代理名，悬停看出口 IP 和地区（最近一次测试的结果），没绑的显示"直连"；代理停用了显示"已停用"（都在"代理"列或"代理"字样后面），
// 代理连不上、暂停调度中时显示"代理故障"（这两种情况账号都不参与调度）。
const props = defineProps<{ account: Account }>()

const paused = computed(() => props.account.proxy_paused_until > Date.now())
const disabled = computed(() => props.account.proxy?.status === 'disabled')
const region = computed(() => (props.account.proxy ? regionText(props.account.proxy) : ''))
</script>

<template>
  <Tooltip v-if="disabled">
    <TooltipTrigger as-child>
      <span class="cursor-default"><DotBadge tone="muted">已停用</DotBadge></span>
    </TooltipTrigger>
    <TooltipContent>{{ account.proxy?.name }} 已停用，这个账号暂停调度；在代理页启用，或给账号换代理</TooltipContent>
  </Tooltip>
  <Tooltip v-else-if="paused">
    <TooltipTrigger as-child>
      <span class="cursor-default"><DotBadge tone="warning">代理故障</DotBadge></span>
    </TooltipTrigger>
    <TooltipContent>{{ account.proxy?.name }} 连不上，暂停调度到 {{ fmtShortTime(account.proxy_paused_until) }}</TooltipContent>
  </Tooltip>
  <Tooltip v-else-if="account.proxy">
    <TooltipTrigger as-child>
      <span class="inline-block max-w-48 cursor-default truncate align-bottom">{{ account.proxy.name }}</span>
    </TooltipTrigger>
    <TooltipContent>
      <template v-if="account.proxy.egress_ip">
        出口 IP：{{ account.proxy.egress_ip }}<template v-if="region"><br />地区：{{ region }}</template>
      </template>
      <template v-else-if="!account.proxy.check_error">未测试</template>
      <template v-if="account.proxy.check_error">
        <br v-if="account.proxy.egress_ip" />最近测试失败：{{ account.proxy.check_error }}
      </template>
    </TooltipContent>
  </Tooltip>
  <span v-else class="text-muted-foreground">直连</span>
</template>
