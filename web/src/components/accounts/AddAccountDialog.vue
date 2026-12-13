<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Check, Circle, CircleAlert, CircleCheck, CircleX, Copy, ExternalLink, FileUp, LoaderCircle } from '@lucide/vue'
import { api, ApiError, type Account, type ImportResult, type OAuthStart, type Proxy } from '@/api/client'
import { upstreamAccount } from '@/lib/brand'
import { copyText } from '@/lib/clipboard'
import { modelCount } from '@/lib/models'
import { accountLabel } from '@/lib/plan'
import { choiceOf, freeProxies } from '@/lib/proxy'
import ProxyChoiceSelect from '@/components/proxies/ProxyChoiceSelect.vue'
import { cn } from '@/lib/utils'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Textarea } from '@/components/ui/textarea'
import BaseDialog from '@/components/BaseDialog.vue'

// 添加账号：登录添加（打开授权页登录上游账号 → 粘贴跳转后的地址），或粘贴凭据、把存着凭据的文件拖进来逐个导入。
// 凭据的格式由上游定：每行一份，整段是 JSON 时对象算一份、数组每项一份。添加时上游先核对凭据、取额度和模型目录；
// 同一个账号添加过的换上新凭据、重新同步。每添加成功一个就通知列表刷新。
// 传了 reauth 时是重新授权这个账号：只有登录，登录的必须是同一个上游账号，沿用它绑定的代理。
const open = defineModel<boolean>('open', { required: true })
// 当前标签页；重新授权时固定是登录。
const tab = defineModel<'login' | 'import'>('tab', { default: 'login' })
const emit = defineEmits<{ added: [] }>()
const props = defineProps<{ proxies: Proxy[]; reauth?: Account | null }>()
const shownTab = computed(() => (props.reauth ? 'login' : tab.value))

// 新账号绑定的代理：有空闲代理时默认自动分配，否则直连。换凭据、导入时的第一个请求就经它出网。
const proxyChoice = ref('none')

function outcome(res: ImportResult): string {
  if (props.reauth) return res.reenabled ? '已重新授权并启用' : '已重新授权'
  if (res.created) return '已添加'
  return res.reenabled ? '已添加过，重新同步并启用' : '已添加过，重新同步'
}
const outcomeDetail = (res: ImportResult) => `${res.account.plan || '套餐未知'} · ${modelCount(res.account.models)} 个模型`

// --- 登录添加 ---

const session = ref<OAuthStart | null>(null)
// sessionFor 是授权会话对应的账号：重新授权的账号 ID，添加账号为 0。
let sessionFor = 0
const starting = ref(false)
const callback = ref('')
const oauthBusy = ref(false)
const oauthError = ref('')
const oauthDone = ref<ImportResult | null>(null)
const now = ref(Date.now())
// 含 // 的属性值写在脚本里再绑定：写在组件的静态属性上，vue-tsc 会把 // 当注释改写，类型检查出错（见 AGENTS.md 前端约定）。
const callbackPlaceholder = 'http://127.0.0.1:…?code=…&state=…'
let timer: number | undefined
const expired = computed(() => !!session.value && now.value >= session.value.expires_at)
const minutesLeft = computed(() => (session.value ? Math.max(0, Math.ceil((session.value.expires_at - now.value) / 60_000)) : 0))

async function startSession() {
  starting.value = true
  const target = props.reauth?.id ?? 0
  try {
    session.value = await api.post<OAuthStart>('/api/admin/accounts/oauth/start', target ? { account_id: target } : undefined)
    sessionFor = target
    now.value = Date.now()
  } catch (e) {
    session.value = null
    oauthError.value = (e as Error).message
  } finally {
    starting.value = false
  }
}

const linkCopied = ref(false)
async function copyLink() {
  if (!session.value || !(await copyText(session.value.auth_url))) return
  linkCopied.value = true
  setTimeout(() => (linkCopied.value = false), 1500)
}

async function completeOAuth() {
  if (!session.value || oauthBusy.value || !callback.value.trim()) return
  oauthBusy.value = true
  oauthError.value = ''
  oauthDone.value = null
  try {
    oauthDone.value = await api.post<ImportResult>('/api/admin/accounts/oauth/complete', {
      session_id: session.value.session_id,
      callback_url: callback.value.trim(),
      proxy: props.reauth ? undefined : choiceOf(proxyChoice.value),
    })
    callback.value = ''
    emit('added')
    // 授权链接只能用一次：添加账号时备好下一个，方便接着添加别的账号；重新授权到此为止。
    session.value = null
    if (!props.reauth) await startSession()
  } catch (e) {
    oauthError.value = (e as Error).message
    // 会话已作废（过期、用过、换凭据失败）：换一个新的授权链接，错误说明留着
    if (e instanceof ApiError && e.code === 'oauth_restart') {
      callback.value = ''
      await startSession()
    }
  } finally {
    oauthBusy.value = false
  }
}

// --- 粘贴凭据 ---

interface Item {
  label: string
  credential: string
  state: 'pending' | 'running' | 'ok' | 'error'
  status: string
  detail: string
}
const credText = ref('')
const credPlaceholder = '粘贴凭据，每行一份'
const inputError = ref('')
// fileNote 是读取文件的结果（读了几个文件、共几份凭据），fileInput 是隐藏的文件选择框，dragging 是文件正拖在输入框上。
const fileNote = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const dragging = ref(false)
const items = ref<Item[]>([])
const importing = ref(false)
const doneCount = computed(() => items.value.filter((i) => i.state === 'ok' || i.state === 'error').length)

// withProxies 给账号条目带上它引用的代理：有的导出文件把代理放在和 accounts 同级的 proxies 列表里，条目用 proxy_key
// 引用。拆成一份份凭据后各自就找不到了，这里把引用的那项放进条目自己的 proxies 里。
function withProxies(x: unknown, proxies: unknown): unknown {
  const key = (x as { proxy_key?: unknown } | null)?.proxy_key
  if (!Array.isArray(proxies) || typeof key !== 'string' || !key) return x
  return { ...(x as object), proxies: proxies.filter((p) => (p as { proxy_key?: unknown } | null)?.proxy_key === key) }
}

// flattenDocuments 把按平台分组的账号文件（{ version, documents: [{ provider, accounts: [...] }] }）摊平成账号列表，
// 每项带上所在文档的 provider（条目自己有的不覆盖），别的平台的由服务端逐条拒绝；没有 accounts 的文档算一项。
function flattenDocuments(docs: unknown[]): unknown[] {
  return docs.flatMap((d) => {
    const doc = d as { provider?: unknown; accounts?: unknown } | null
    if (!Array.isArray(doc?.accounts)) return [{ provider: doc?.provider }]
    return doc.accounts.map((x) => (x && typeof x === 'object' ? { provider: doc.provider, ...x } : x))
  })
}

// credentialsOf 取文本里的凭据：整段是 JSON 对象时是一份，JSON 数组每项一份（字符串原样，对象转成 JSON），
// 导出文件那样把账号放在 accounts（或 data.accounts）数组里的也是每项一份（带上引用的代理，见 withProxies），
// 按平台分组的账号文件（documents）里的每个账号一份；否则每行一份，去掉空行和 # 开头的注释。去重。
function credentialsOf(text: string): string[] {
  const t = text.trim()
  let list: string[] | null = null
  if (t.startsWith('{') || t.startsWith('[')) {
    try {
      let v: unknown = JSON.parse(t)
      const docs = (v as { documents?: unknown } | null)?.documents
      if (Array.isArray(docs)) v = flattenDocuments(docs)
      const data = (v as { data?: { accounts?: unknown } } | null)?.data
      if (data?.accounts) v = data
      const doc = v as { accounts?: unknown; proxies?: unknown } | null
      if (Array.isArray(doc?.accounts)) v = doc.accounts.map((x) => withProxies(x, doc.proxies))
      if (Array.isArray(v)) list = v.map((x) => (typeof x === 'string' ? x.trim() : JSON.stringify(x)))
      else if (v && typeof v === 'object') list = [t]
    } catch {
      // 不是完整的 JSON，按行拆
    }
  }
  list ??= t.split(/\r?\n/).map((line) => line.trim()).filter((c) => !c.startsWith('#'))
  return [...new Set(list.filter(Boolean))]
}

// maskCredential 是导入列表里还没导入完时的称呼：JSON 写"凭据 n"，其余留前 4 位和后 4 位。
function maskCredential(c: string, i: number): string {
  if (c.startsWith('{')) return `凭据 ${i + 1}`
  return c.length <= 10 ? `${c.slice(0, 2)}…` : `${c.slice(0, 4)}…${c.slice(-4)}`
}

// oneLine 把 JSON 凭据压成一行，其余原样。
function oneLine(c: string): string {
  try {
    return c.startsWith('{') ? JSON.stringify(JSON.parse(c)) : c
  } catch {
    return c
  }
}

// readFiles 读文件里的凭据（见 credentialsOf），和输入框里已有的合并去重，由使用者确认后点导入。只在浏览器里读，不上传文件。
async function readFiles(files: File[]) {
  if (!files.length || importing.value) return
  inputError.value = ''
  fileNote.value = ''
  const read: string[] = []
  const failed: string[] = []
  for (const file of files) {
    try {
      const creds = credentialsOf(await file.text())
      if (!creds.length) throw new Error('没有凭据')
      read.push(...creds)
    } catch (e) {
      failed.push(`${file.name}（${(e as Error).message}）`)
    }
  }
  if (read.length) {
    // 合并后一份一行：JSON 凭据压成一行，按行拆回来时不会散开
    const all = [...new Set([...credentialsOf(credText.value), ...read].map(oneLine))]
    credText.value = all.join('\n')
    fileNote.value = `已读取 ${files.length - failed.length} 个文件，共 ${read.length} 份凭据`
  }
  if (failed.length) inputError.value = `读不了：${failed.join('、')}`
}
function onPick(e: Event) {
  const input = e.target as HTMLInputElement
  readFiles([...(input.files ?? [])])
  input.value = '' // 同一个文件可以再选一次
}
function onDrop(e: DragEvent) {
  dragging.value = false
  readFiles([...(e.dataTransfer?.files ?? [])])
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

// 逐个导入，间隔 2 秒，不一起打到上游。
async function runImport() {
  inputError.value = ''
  fileNote.value = ''
  const creds = credentialsOf(credText.value)
  if (!creds.length) {
    inputError.value = '没有可导入的凭据'
    return
  }
  items.value = creds.map((credential, i) => ({ label: maskCredential(credential, i), credential, state: 'pending', status: '等待', detail: '' }))
  importing.value = true
  credText.value = ''
  for (const [i, it] of items.value.entries()) {
    if (i > 0) await sleep(2000)
    it.state = 'running'
    it.status = '导入中'
    try {
      const res = await api.post<ImportResult>('/api/admin/accounts/import', { credential: it.credential, proxy: choiceOf(proxyChoice.value) })
      it.state = 'ok'
      it.label = accountLabel(res.account)
      it.status = outcome(res)
      it.detail = outcomeDetail(res)
      emit('added')
    } catch (e) {
      it.state = 'error'
      it.status = '失败'
      it.detail = (e as Error).message
    }
    it.credential = '' // 导入完不再留着明文
  }
  importing.value = false
}

// 打开弹窗、切到登录时备好授权链接：链接是真正的 <a>，点击直接打开，不会被拦截弹窗。
// 已有的链接过期了，或是给别的账号（添加和重新授权之间切换）的，换一个新的。
watch(
  [open, shownTab, () => props.reauth?.id ?? 0],
  ([o, t, target], prev) => {
    if (o && !prev?.[0]) {
      now.value = Date.now()
      proxyChoice.value = freeProxies(props.proxies) ? 'auto' : 'none'
    }
    const stale = !session.value || expired.value || sessionFor !== target
    if (o && t === 'login' && !starting.value && stale) {
      oauthError.value = ''
      startSession()
    }
    if (o && timer === undefined) timer = window.setInterval(() => (now.value = Date.now()), 5000)
    if (!o) {
      window.clearInterval(timer)
      timer = undefined
      callback.value = ''
      oauthError.value = ''
      oauthDone.value = null
      if (!importing.value) items.value = []
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => window.clearInterval(timer))
</script>

<template>
  <BaseDialog
    v-model:open="open"
    :title="reauth ? '重新授权' : '添加账号'"
    :description="reauth ? `用 ${accountLabel(reauth)} 登录，换上新凭据；代理和设置不变。` : '先核对并取额度和模型；已有的账号换上新凭据。'"
    size="lg"
  >
    <div v-if="!reauth" class="grid min-w-0 gap-2">
      <Label for="add-proxy">代理</Label>
      <ProxyChoiceSelect id="add-proxy" v-model="proxyChoice" :proxies="proxies" allow-auto :disabled="importing || oauthBusy" />
      <p class="text-xs text-muted-foreground">新账号从添加起都经这个代理，凭据里指定了代理的按凭据；已有的账号不变。</p>
    </div>

    <Tabs :model-value="shownTab" class="min-w-0 gap-4" @update:model-value="(v) => (tab = v as 'login' | 'import')">
      <TabsList v-if="!reauth" class="w-full">
        <TabsTrigger value="login">登录添加</TabsTrigger>
        <TabsTrigger value="import">粘贴凭据</TabsTrigger>
      </TabsList>

      <TabsContent value="login" class="min-w-0 space-y-5">
        <section class="space-y-2.5">
          <h3 class="flex items-start gap-2 text-sm font-semibold">
            <span class="flex size-5 shrink-0 items-center justify-center rounded-full bg-muted text-xs">1</span>
            {{ reauth ? `打开授权页，用 ${accountLabel(reauth)} 登录` : `打开授权页，用要添加的 ${upstreamAccount} 账号登录` }}
          </h3>
          <div class="flex flex-wrap items-center gap-2 pl-7">
            <Button v-if="expired" size="sm" :disabled="starting" @click="startSession">重新生成链接</Button>
            <Button v-else-if="session" as="a" size="sm" :href="session.auth_url" target="_blank" rel="noopener noreferrer">
              打开授权页<ExternalLink />
            </Button>
            <Button v-else size="sm" :disabled="starting" @click="startSession">{{ starting ? '正在生成链接…' : '生成链接' }}</Button>
            <Button variant="outline" size="sm" :disabled="!session || expired" @click="copyLink">
              <Check v-if="linkCopied" /><Copy v-else />{{ linkCopied ? '已复制' : '复制链接' }}
            </Button>
            <span v-if="session && !expired" class="text-xs text-muted-foreground">{{ minutesLeft }} 分钟内有效</span>
            <span v-else-if="expired" class="text-xs text-muted-foreground">链接已过期</span>
          </div>
          <p class="pl-7 text-xs text-muted-foreground">浏览器里登录着别的账号时，复制链接到无痕窗口打开。</p>
        </section>

        <section class="space-y-2.5">
          <h3 class="flex items-start gap-2 text-sm font-semibold">
            <span class="flex size-5 shrink-0 items-center justify-center rounded-full bg-muted text-xs">2</span>
            <Label for="oauth-callback" class="font-semibold">粘贴登录后的地址</Label>
          </h3>
          <div class="space-y-2 pl-7">
            <p class="text-xs text-muted-foreground">登录后浏览器会跳到一个打不开的 127.0.0.1 页面，这是正常的，把地址栏里的完整地址复制过来。</p>
            <Input
              id="oauth-callback"
              v-model="callback"
              class="font-mono text-xs"
              :placeholder="callbackPlaceholder"
              autocomplete="off"
              spellcheck="false"
              @keydown.enter="completeOAuth"
            />
          </div>
        </section>

        <Alert v-if="oauthError" variant="destructive">
          <CircleAlert />
          <AlertDescription class="wrap-anywhere">{{ oauthError }}</AlertDescription>
        </Alert>
        <Alert v-else-if="oauthDone">
          <!-- Alert 会把图标设成 text-current，用 ! 保留绿色 -->
          <CircleCheck class="text-emerald-600! dark:text-emerald-400!" />
          <AlertTitle>{{ outcome(oauthDone) }} {{ accountLabel(oauthDone.account) }}</AlertTitle>
          <AlertDescription>
            {{ outcomeDetail(oauthDone) }}{{ reauth ? '' : '。要继续添加，用新的授权链接再走一遍' }}
          </AlertDescription>
        </Alert>
      </TabsContent>

      <TabsContent value="import" class="min-w-0 space-y-2">
        <div class="flex items-center justify-between gap-2">
          <Label for="import-creds">凭据</Label>
          <Button variant="outline" size="xs" :disabled="importing" @click="fileInput?.click()"><FileUp />选择文件</Button>
          <input ref="fileInput" type="file" multiple accept=".txt,.json,text/plain,application/json" class="hidden" @change="onPick" />
        </div>
        <!-- 随内容长高，从约 6 行到约 16 行，再多在框内滚动。文本文件也可以直接拖进来 -->
        <Textarea
          id="import-creds"
          v-model="credText"
          :disabled="importing"
          spellcheck="false"
          autocomplete="off"
          :class="cn('max-h-72 min-h-28 overflow-y-auto font-mono text-xs break-all', dragging && 'border-ring ring-3 ring-ring/50')"
          :placeholder="credPlaceholder"
          @dragover.prevent="dragging = !importing"
          @dragleave="dragging = false"
          @drop.prevent="onDrop"
        />
        <p class="text-xs text-muted-foreground">每行一份，JSON 数组每项一份；文件可直接拖进来。</p>
        <p v-if="fileNote" class="text-xs text-muted-foreground">{{ fileNote }}</p>
        <p v-if="inputError" class="text-sm text-destructive">{{ inputError }}</p>
        <ul v-if="items.length" class="divide-y rounded-md border text-sm" aria-live="polite">
          <li v-for="(it, i) in items" :key="i" class="flex gap-2 px-3 py-2">
            <LoaderCircle v-if="it.state === 'running'" class="mt-0.5 size-4 shrink-0 animate-spin text-muted-foreground" />
            <CircleCheck v-else-if="it.state === 'ok'" class="mt-0.5 size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
            <CircleX v-else-if="it.state === 'error'" class="mt-0.5 size-4 shrink-0 text-destructive" />
            <Circle v-else class="mt-0.5 size-4 shrink-0 text-muted-foreground/50" />
            <div class="min-w-0 flex-1">
              <div class="flex items-baseline justify-between gap-3">
                <span class="truncate">{{ it.label }}</span>
                <span :class="['shrink-0 text-xs', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">{{ it.status }}</span>
              </div>
              <p v-if="it.detail" :class="['text-xs wrap-anywhere', it.state === 'error' ? 'text-destructive' : 'text-muted-foreground']">
                {{ it.detail }}
              </p>
            </div>
          </li>
        </ul>
      </TabsContent>
    </Tabs>

    <template #footer>
      <Button variant="outline" @click="open = false">关闭</Button>
      <Button v-if="shownTab === 'login'" :disabled="!session || expired || !callback.trim() || oauthBusy" @click="completeOAuth">
        {{ oauthBusy ? (reauth ? '授权中…' : '添加中…') : reauth ? '完成授权' : '完成添加' }}
      </Button>
      <Button v-else :disabled="importing || !credText.trim()" @click="runImport">
        {{ importing ? `导入中 ${doneCount}/${items.length}` : '导入' }}
      </Button>
    </template>
  </BaseDialog>
</template>
