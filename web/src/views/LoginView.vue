<script setup lang="ts">
import { onMounted, ref, useTemplateRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Eye, EyeOff, Loader2 } from '@lucide/vue'
import { ApiError, fetchSession, isDemo, setAdminPassword } from '@/api/client'
import { appName, repoUrl } from '@/lib/brand'
import { versionInfo } from '@/lib/version'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Field, FieldError, FieldLabel } from '@/components/ui/field'
import { InputGroup, InputGroupAddon, InputGroupButton, InputGroupInput } from '@/components/ui/input-group'
import GitHubIcon from '@/components/GitHubIcon.vue'
import LogoMark from '@/components/LogoMark.vue'
import ThemeToggle from '@/components/ThemeToggle.vue'

// 登录：提交时先用输入的口令请求 /api/admin/session 当场校验，对了才保存并进入；口令失效被踢回来时
// 地址里带着 redirect，登录后回到原来的页面。
// 照顾密码管理器（1Password 等）：它们填完口令紧接着点登录，中间不让页面更新，所以登录按钮不能因为口令为空而禁用
// （点到的会是还没更新的禁用按钮，点了没反应）；提交时以输入框里的值为准，不依赖填充时派发 input 事件。
const route = useRoute()
const router = useRouter()
// 演示站的口令固定是 demo，预先填好。
const pw = ref(isDemo ? 'demo' : '')
const show = ref(false)
const error = ref('')
const busy = ref(false)
const input = useTemplateRef<{ $el: HTMLInputElement }>('input')

onMounted(() => input.value?.$el?.focus())

// 只回到站内路径，防止 redirect 被构造成跳到别的网站。
function target(): string {
  const r = route.query.redirect
  return typeof r === 'string' && r.startsWith('/') && !r.startsWith('//') && !r.startsWith('/login') ? r : '/'
}

async function submit() {
  if (busy.value) return
  pw.value = input.value?.$el?.value ?? pw.value
  if (!pw.value) {
    error.value = '输入管理口令'
    input.value?.$el?.focus()
    return
  }
  busy.value = true
  error.value = ''
  try {
    versionInfo.value = await fetchSession(pw.value) // 进去后侧边栏直接有版本号，不跳动
    setAdminPassword(pw.value)
    await router.replace(target())
  } catch (e) {
    // 401 口令不对；429 是错误口令太多被暂时锁定，API 客户端已换成带等待时间的中文说明。
    if (e instanceof ApiError && (e.status === 401 || e.status === 429)) {
      error.value = e.status === 401 ? '口令不对' : e.message
    } else {
      error.value = `连不上服务：${(e as Error).message}`
    }
    input.value?.$el?.focus()
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="relative isolate flex min-h-dvh flex-col items-center justify-center overflow-hidden bg-background px-4 py-16">
    <!-- 背景：顶部的品牌色柔光，纯 CSS，离线可用。不铺网格之类的纹理，免得线条穿过文字干扰阅读 -->
    <div
      aria-hidden="true"
      class="pointer-events-none absolute top-0 left-1/2 -z-10 h-80 w-[min(44rem,100%)] -translate-x-1/2 -translate-y-1/2 rounded-full bg-violet-500/20 blur-3xl"
    />

    <!-- 登录前也能切换主题、去仓库。ThemeToggle 的根不渲染元素，按钮直接排在这一行里 -->
    <div class="absolute top-[max(0.75rem,env(safe-area-inset-top))] right-3 flex items-center gap-1">
      <ThemeToggle />
      <Button variant="ghost" size="icon" as-child>
        <a :href="repoUrl" target="_blank" rel="noopener noreferrer" aria-label="GitHub"><GitHubIcon class="size-4" /></a>
      </Button>
    </div>

    <div class="w-full max-w-sm">
      <div class="mb-8 flex flex-col items-center gap-5 text-center">
        <LogoMark class="size-12 rounded-xl shadow-lg shadow-violet-500/25" />
        <div class="space-y-1.5">
          <h1 class="text-2xl font-semibold tracking-tight">登录 {{ appName }}</h1>
          <p class="text-sm text-muted-foreground">{{ isDemo ? '演示站，口令是 demo，数据是模拟的' : '输入启动时设置的管理口令' }}</p>
        </div>
      </div>

      <Card class="bg-card/70 shadow-xl shadow-violet-950/5 backdrop-blur-md">
        <CardContent>
          <form class="grid gap-5" @submit.prevent="submit">
            <!-- 给密码管理器的用户名：只有口令框的表单，1Password 等有时认不准，保存的条目也没有用户名 -->
            <input type="text" name="username" autocomplete="username" value="admin" hidden />
            <Field :data-invalid="!!error || undefined">
              <FieldLabel for="admin-password">管理口令</FieldLabel>
              <InputGroup>
                <InputGroupInput
                  id="admin-password"
                  ref="input"
                  v-model="pw"
                  :type="show ? 'text' : 'password'"
                  name="password"
                  autocomplete="current-password"
                  placeholder="CODEX2API_ADMIN_PASSWORD"
                  :aria-invalid="!!error || undefined"
                  aria-describedby="admin-password-error"
                  @input="error = ''"
                />
                <InputGroupAddon align="inline-end">
                  <InputGroupButton size="icon-xs" :aria-label="show ? '隐藏口令' : '显示口令'" @click="show = !show">
                    <EyeOff v-if="show" />
                    <Eye v-else />
                  </InputGroupButton>
                </InputGroupAddon>
              </InputGroup>
              <FieldError id="admin-password-error" :errors="error ? [error] : []" />
            </Field>
            <Button type="submit" class="w-full" :disabled="busy">
              <Loader2 v-if="busy" class="animate-spin" />{{ busy ? '验证中…' : '登录' }}
            </Button>
          </form>
        </CardContent>
      </Card>
    </div>
  </div>
</template>
