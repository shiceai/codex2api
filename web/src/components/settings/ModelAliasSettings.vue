<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { EyeOff } from '@lucide/vue'
import {
  api,
  errorMessage,
  type AliasTestResult,
  type ModelAliasResponse,
  type ModelAliasSettings,
  type ModelListResponse,
  type ModelListSettings,
  type PublicModel,
} from '@/api/client'
import { hiddenBy as hiddenByRule, hiddenRules, publicModelNames } from '@/lib/models'
import { cn } from '@/lib/utils'
import { toastError } from '@/lib/toast'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import LoadError from '@/components/LoadError.vue'
import SettingCard from './SettingCard.vue'
import SettingGrid from './SettingGrid.vue'
import SettingRow from './SettingRow.vue'
import UnsavedBar from './UnsavedBar.vue'
import { Button } from '@/components/ui/button'

// 设置页"模型"标签：模型别名（客户端用的模型名不在号池里时，按规则换成号池里的模型，所有接口都生效，"试一下"按已保存
// 的规则解析）、对外模型列表（隐藏的模型、列出自定义别名）。别名和模型列表共用下面的保存条；思考过程（ThinkingCard）
// 切换即保存，不走保存条。
const form = ref<ModelAliasSettings | null>(null)
const presets = ref<ModelAliasResponse['presets']>([])
const saved = ref('')
const loadError = ref('')
const saving = ref(false)

// 对外模型列表：隐藏规则和列出别名的开关（list）、号池对外列出的模型和能列出的自定义别名（不管规则和开关，
// 按已保存的别名规则，预览和点选用）。
const list = ref<ModelListSettings | null>(null)
const listSaved = ref('')
const publicModels = ref<ModelListResponse['models']>([])
const aliasModels = ref<ModelListResponse['aliases']>([])

const testModel = ref('claude-haiku-5-5')
const testing = ref(false)
const result = ref<AliasTestResult | null>(null)


const aliasDirty = computed(() => !!form.value && JSON.stringify(form.value) !== saved.value)
const listDirty = computed(() => !!list.value && JSON.stringify(list.value) !== listSaved.value)
const dirty = computed(() => aliasDirty.value || listDirty.value)

function apply(res: ModelAliasResponse) {
  form.value = { ...res.settings }
  presets.value = res.presets ?? []
  saved.value = JSON.stringify(res.settings)
}
function applyList(res: ModelListResponse) {
  list.value = { ...res.settings }
  listSaved.value = JSON.stringify(res.settings)
  publicModels.value = res.models ?? []
  aliasModels.value = res.aliases ?? []
}

onMounted(async () => {
  try {
    const [aliases, models] = await Promise.all([
      api.get<ModelAliasResponse>('/api/admin/settings/model-aliases'),
      api.get<ModelListResponse>('/api/admin/settings/model-list'),
    ])
    apply(aliases)
    applyList(models)
  } catch (e) {
    loadError.value = errorMessage(e)
  }
})

// 隐藏规则的预览和点选（匹配规则见 lib/models.ts，和服务端一样）。
const hidePatterns = computed(() => hiddenRules(list.value?.hidden ?? ''))
const hiddenBy = (m: PublicModel) => hiddenByRule(hidePatterns.value, m)
// ownRule：规则就是这个模型自己的完整名字（哪种写法都算）。
const ownRule = (m: PublicModel, rule: string) => publicModelNames(m).includes(rule)
// 预览的对外模型：号池的模型，开关打开时后面加上能列出的别名（target 是别名的目标）。
type PreviewModel = PublicModel & { target?: string }
const previewModels = computed<PreviewModel[]>(() => [
  ...publicModels.value,
  ...(list.value?.list_aliases ? aliasModels.value.map((a) => ({ id: a.id, name: a.id, target: a.target })) : []),
])
const hiddenCount = computed(() => previewModels.value.filter((m) => hiddenBy(m)).length)
// 点一个模型：列着的加一行它的完整名字；被它自己那行隐藏的删掉那行；被通配规则隐藏的要改规则，点了不动。
function toggleModel(m: PublicModel) {
  if (!list.value) return
  const rule = hiddenBy(m)
  if (!rule) {
    const text = list.value.hidden
    list.value.hidden = text && !text.endsWith('\n') ? `${text}\n${m.id}` : `${text}${m.id}`
  } else if (ownRule(m, rule)) {
    list.value.hidden = list.value.hidden
      .split('\n')
      .filter((l) => l.trim().toLowerCase() !== rule)
      .join('\n')
  }
}

// 保存改过的部分（别名、隐藏规则各自保存，一边失败不影响另一边）。
async function save() {
  saving.value = true
  try {
    if (aliasDirty.value && form.value) {
      try {
        apply(await api.put<ModelAliasResponse>('/api/admin/settings/model-aliases', form.value))
        result.value = null // 规则变了，之前的试解析结果作废
        // 能列出的别名按已保存的规则算：重新取一次，只换别名，不动没保存的隐藏规则；取不到时预览下次进页面再更新
        api
          .get<ModelListResponse>('/api/admin/settings/model-list')
          .then((res) => (aliasModels.value = res.aliases ?? []))
          .catch(() => {})
      } catch (e) {
        toastError('保存模型别名失败', e)
      }
    }
    if (listDirty.value && list.value) {
      try {
        applyList(await api.put<ModelListResponse>('/api/admin/settings/model-list', list.value))
      } catch (e) {
        toastError('保存模型列表失败', e)
      }
    }
  } finally {
    saving.value = false
  }
}

function discard() {
  form.value = JSON.parse(saved.value)
  list.value = JSON.parse(listSaved.value)
}

async function test() {
  const model = testModel.value.trim()
  if (!model) return
  testing.value = true
  try {
    result.value = await api.post<AliasTestResult>('/api/admin/settings/model-aliases/test', { model })
  } catch (e) {
    toastError('解析失败', e)
  } finally {
    testing.value = false
  }
}
</script>

<template>
  <LoadError v-if="loadError" :message="loadError" />
  <div v-else-if="form" class="space-y-6">
    <SettingGrid>
      <SettingCard title="模型别名" description="客户端用的模型名不在号池里时，换成号池里的模型">
        <template #info>
          <p>先看原名在不在号池目录里（Claude 的 Anthropic 写法如 claude-sonnet-4-5-20250929 按 Kiro 的模型 ID 认）；不在就去掉末尾的 [1m] 这类标记和 -20261015 这类日期再看；还不在就按规则找，第一条匹配的生效。</p>
          <p>密钥的"允许的模型"按换过之后的模型判断；用量记录里的请求模型仍是客户端原来的名字。</p>
        </template>
        <SettingRow v-if="presets.length" label="启用预置规则" description="Claude Code 等客户端用的官方模型名" input-id="alias-presets">
          <Popover>
            <PopoverTrigger as-child>
              <Button variant="link" size="xs" class="h-auto px-0 text-muted-foreground">看清单（{{ presets.length }}）</Button>
            </PopoverTrigger>
            <PopoverContent align="end" class="w-80">
              <div class="mb-2 text-sm font-semibold">预置规则</div>
              <ul class="space-y-1 text-sm">
                <li v-for="p in presets" :key="p.pattern" class="flex items-center gap-2">
                  <span>{{ p.pattern }}</span><span class="text-muted-foreground">→</span><span>{{ p.target }}</span>
                </li>
              </ul>
            </PopoverContent>
          </Popover>
          <Switch id="alias-presets" v-model="form.use_presets" />
        </SettingRow>
        <!-- 规则里的 => 关掉字体的上下文替换（calt），否则显示成箭头，照着输入箭头字符的规则不生效 -->
        <Field class="py-4 first:pt-0">
          <FieldLabel for="alias-rules">自定义规则</FieldLabel>
          <Textarea
            id="alias-rules"
            v-model="form.rules"
            rows="6"
            spellcheck="false"
            class="text-[13px] [font-feature-settings:'calt'_0]"
            placeholder="claude-3*haiku* => claude-haiku-4.5&#10;# 旧版本统一用新模型：&#10;claude-3-7-sonnet => claude-sonnet-4.5"
          />
          <FieldDescription class="[font-feature-settings:'calt'_0]">每行一条 别名 =&gt; 目标，别名可以用 * 通配，# 开头是注释</FieldDescription>
        </Field>
        <Field class="pt-4">
          <FieldLabel for="alias-test">试一下</FieldLabel>
          <form class="flex gap-2" @submit.prevent="test">
            <Input id="alias-test" v-model="testModel" placeholder="如 claude-sonnet-5-5-20261015" class="min-w-0 flex-1" />
            <Button type="submit" variant="outline" :disabled="testing || !testModel.trim()">解析</Button>
          </form>
          <FieldDescription>按已保存的规则，看一个模型名最终用哪个模型</FieldDescription>
          <dl v-if="result" class="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
            <dt class="text-muted-foreground">命中规则</dt>
            <dd v-if="result.rule">{{ result.rule.pattern }} → {{ result.rule.target }}</dd>
            <dd v-else class="text-muted-foreground">没有（{{ result.target === result.model.toLowerCase() ? '原名' : '去掉后缀后' }}直接用）</dd>
            <dt class="text-muted-foreground">交给号池</dt>
            <dd class="wrap-anywhere">{{ result.target }}</dd>
            <dt class="text-muted-foreground">实际模型</dt>
            <dd v-if="result.resolved" class="wrap-anywhere">{{ result.resolved }}</dd>
            <dd v-else class="text-destructive">号池里没有这个模型</dd>
          </dl>
        </Field>
      </SettingCard>
      <SettingCard v-if="list" title="模型列表" description="调整下游获取到的模型列表，不影响调用">
        <template #info>
          <p>只影响 /v1/models 的列表；隐藏的模型按名字查单个模型和调用都不受影响，管理端照常显示全部模型。</p>
          <p>写通配规则（如 claude-*）时，以后上游新加的同类模型也一起隐藏。想让某个密钥用不了某些模型，在密钥的"允许的模型"里限制。</p>
          <p>列出的别名排在号池模型后面，显示名就是别名。只列按名字调用真能用的：对应的模型在号池里；和号池模型同名的、被前面的规则抢先的不列。密钥的"允许的模型"按对应的模型判断。</p>
          <p>号池本来就认的名字（如带日期的 claude-haiku-4-5-20251001）不走规则，照它实际对应的模型列出。</p>
        </template>
        <SettingRow label="列出自定义别名" description="不带 * 的别名也出现在模型列表里" input-id="list-aliases">
          <Switch id="list-aliases" v-model="list.list_aliases" />
        </SettingRow>
        <Field class="py-4">
          <FieldLabel for="hidden-models">隐藏的模型</FieldLabel>
          <Textarea
            id="hidden-models"
            v-model="list.hidden"
            rows="4"
            spellcheck="false"
            class="text-[13px]"
            placeholder="gpt-*&#10;claude-haiku-4.5"
          />
          <FieldDescription>每行一个完整模型名，或用 * 通配；# 开头是注释</FieldDescription>
        </Field>
        <!-- 号池对外列出的模型（开关打开时后面是别名，标"别名"）：被隐藏的虚线框、灰字带图标。点一下把它的完整名字
             加进或移出规则，被通配规则隐藏的要改规则 -->
        <div class="space-y-2 pt-4">
          <div class="flex items-baseline justify-between gap-3 text-sm">
            对外模型
            <span class="text-xs text-muted-foreground tabular-nums">隐藏 {{ hiddenCount }} 个，列出 {{ previewModels.length - hiddenCount }} 个</span>
          </div>
          <p v-if="!publicModels.length" class="text-xs text-muted-foreground">号池里还没有模型目录</p>
          <div class="flex flex-wrap gap-1.5">
            <template v-for="m in previewModels" :key="m.id">
              <button
                v-for="rule in [hiddenBy(m)]"
                :key="rule"
                type="button"
                :class="
                  cn(
                    'inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs outline-none focus-visible:ring-2 focus-visible:ring-ring/50',
                    !rule && 'cursor-pointer hover:bg-muted',
                    rule && 'border-dashed text-muted-foreground',
                    rule && ownRule(m, rule) && 'cursor-pointer hover:text-foreground',
                    rule && !ownRule(m, rule) && 'cursor-default',
                  )
                "
                :title="
                  (m.target ? `别名，换成 ${m.target}。` : '') +
                  (!rule ? `点击隐藏 ${m.name}` : ownRule(m, rule) ? `已隐藏，点击恢复列出` : `由 ${rule} 隐藏，要列出得改这条规则`)
                "
                @click="toggleModel(m)"
              >
                <EyeOff v-if="rule" class="size-3" />
                {{ m.id }}
                <span v-if="m.target" class="text-muted-foreground">别名</span>
              </button>
            </template>
          </div>
        </div>
      </SettingCard>
    </SettingGrid>

    <UnsavedBar :dirty="dirty" :saving="saving" @save="save" @discard="discard" />
  </div>
</template>
