import { ref } from 'vue'

// 接入页：接口地址（默认当前管理端的地址，改过的记在浏览器）、刚新建的 Key（只在内存里，见 guideKey）、
// 各客户端的配置示例。示例和 README 里各客户端的写法保持一致。

// guideKey 是在"密钥"页新建后带过来的完整 Key：只放在内存里，不进地址栏、不存浏览器，刷新页面就没了。
export const guideKey = ref('')

// 没有带过来 Key 时示例里的占位，和 README 一致。
export const keyPlaceholder = 'codex-xxxxxxxx'

const baseStorageKey = 'codex2api_guide_base'

// 接口地址：客户端访问网关用的地址。反向代理或内网访问时可能和打开管理端的地址不同，可以改，改过的记在浏览器。
export function defaultBase(): string {
  return location.origin
}
export function loadBase(): string {
  return localStorage.getItem(baseStorageKey) || defaultBase()
}
export function saveBase(v: string) {
  const base = v.trim().replace(/\/+$/, '')
  if (!base || base === defaultBase()) localStorage.removeItem(baseStorageKey)
  else localStorage.setItem(baseStorageKey, base)
}

export interface Snippet {
  label: string // 代码块标题，如 bash、~/.codex/config.toml
  code: string
}

export interface GuideClient {
  id: string
  label: string
  intro: string // 一句话步骤
  steps?: string[] // 没有代码时的分步说明（Cherry Studio）
  snippets: Snippet[]
  notes: string[] // 要点，最多三条
}

// buildClients 按接口地址、Key、模型生成各客户端的示例。base 不带结尾的 /。
export function buildClients(base: string, key: string, model: string): GuideClient[] {
  const k = key || keyPlaceholder
  return [
    {
      id: 'codex',
      label: 'Codex',
      intro: '把 Key 放进环境变量 CODEX2API_KEY，再在 ~/.codex/config.toml 里加一个服务商。',
      snippets: [
        { label: 'bash / zsh', code: `export CODEX2API_KEY=${k}` },
        { label: 'PowerShell', code: `$env:CODEX2API_KEY = "${k}"` },
        {
          label: '~/.codex/config.toml',
          code: `model = "${model}"\nmodel_provider = "codex2api"\n\n[model_providers.codex2api]\nname = "Codex2API"\nbase_url = "${base}/v1"\nenv_key = "CODEX2API_KEY"\nwire_api = "responses"\nsupports_websockets = true\nmodel_catalog_url = "${base}/v1/models"\n\n[model_providers.codex2api.capabilities]\nremote_compaction = "v2"\n\n[model_providers.codex2api.http_headers]\nX-OpenAI-Actor-Authorization = "proxy-managed"`,
        },
      ],
      notes: [
        'supports_websockets 让 CLI 经 WebSocket 连，同一会话复用连接、只发新增的内容；经反向代理时要转发升级请求。',
        'model_catalog_url 让 CLI 用网关的模型目录（能力、推理档位和上游一致），思考强度原样交给上游。',
        'remote_compaction 让长会话由上游压缩（和直连官方一样），不写时 CLI 在本地把历史换成文字摘要。',
        'http_headers 里的头让 CLI 开启生图工具，生图派给号池里的付费账号、消耗它们的额度。',
      ],
    },
    {
      id: 'claude-code',
      label: 'Claude Code',
      intro: `先在"设置 → 模型 → 模型别名"里加一条 claude-* => ${model}，再设好两个环境变量启动 Claude Code。`,
      snippets: [
        { label: 'bash / zsh', code: `export ANTHROPIC_BASE_URL=${base}\nexport ANTHROPIC_AUTH_TOKEN=${k}\nclaude` },
        { label: 'PowerShell', code: `$env:ANTHROPIC_BASE_URL = "${base}"\n$env:ANTHROPIC_AUTH_TOKEN = "${k}"\nclaude` },
      ],
      notes: [
        'Claude Code 默认发 claude-* 模型名，没有别名时找不到模型；也可以用 ANTHROPIC_MODEL 直接写号池里的模型名。',
        'Key 要放在 ANTHROPIC_AUTH_TOKEN：放在 ANTHROPIC_API_KEY 时，没登录过的 Claude Code 会提示 Not logged in。',
        '思考强度和思考预算换成上游的推理档位，WebSearch 转成上游的联网搜索。',
      ],
    },
    {
      id: 'openai',
      label: 'OpenAI SDK',
      intro: 'Base URL 填接口地址加 /v1，API Key 填你的 Key。Responses 和 Chat Completions 都能用。',
      snippets: [
        {
          label: 'Responses',
          code: `from openai import OpenAI\n\nclient = OpenAI(base_url="${base}/v1", api_key="${k}")\nresp = client.responses.create(\n    model="${model}",\n    input="你好",\n)\nprint(resp.output_text)`,
        },
        {
          label: 'Chat Completions',
          code: `resp = client.chat.completions.create(\n    model="${model}",\n    messages=[{"role": "user", "content": "你好"}],\n)\nprint(resp.choices[0].message.content)`,
        },
      ],
      notes: [
        '要思考时 Responses 传 reasoning={"effort": "high"}，Chat Completions 传 reasoning_effort，思考摘要在 reasoning_content。',
        'Responses 只支持无状态的用法：每轮带上完整对话。',
        '客户端用的模型名不在号池里时，在"设置 → 模型 → 模型别名"里加规则映射。',
      ],
    },
    {
      id: 'anthropic',
      label: 'Anthropic SDK',
      intro: 'base_url 填接口地址（不带 /v1），api_key 填你的 Key。',
      snippets: [
        {
          label: 'Python',
          code: `from anthropic import Anthropic\n\nclient = Anthropic(base_url="${base}", api_key="${k}")\nresp = client.messages.create(\n    model="${model}",\n    max_tokens=1024,\n    messages=[{"role": "user", "content": "你好"}],\n)\nprint(resp.content[0].text)`,
        },
      ],
      notes: ['要思考时传 thinking 或 output_config.effort；思考块带签名，多轮对话时原样带回。'],
    },
    {
      id: 'cherry-studio',
      label: 'Cherry Studio',
      intro: '在"设置 → 模型服务"里添加一个提供商。',
      steps: [
        '提供商类型选 OpenAI-Response（或 OpenAI）。',
        `API 地址填 ${base}。`,
        'API 密钥填你的 Key，点"管理"拉取模型列表，勾选要用的模型。',
      ],
      snippets: [
        { label: 'API 地址', code: base },
        { label: 'API 密钥', code: k },
      ],
      notes: [],
    },
    {
      id: 'curl',
      label: 'curl',
      intro: '发一条消息，确认 Key 和模型能用。',
      snippets: [
        {
          label: 'Responses',
          code: `curl ${base}/v1/responses \\\n  -H "Authorization: Bearer ${k}" \\\n  -H "Content-Type: application/json" \\\n  -d '{"model":"${model}","input":"你好"}'`,
        },
        {
          label: 'Chat Completions',
          code: `curl ${base}/v1/chat/completions \\\n  -H "Authorization: Bearer ${k}" \\\n  -H "Content-Type: application/json" \\\n  -d '{"model":"${model}","messages":[{"role":"user","content":"你好"}]}'`,
        },
        {
          label: 'Anthropic Messages',
          code: `curl ${base}/v1/messages \\\n  -H "x-api-key: ${k}" \\\n  -H "Content-Type: application/json" \\\n  -d '{"model":"${model}","max_tokens":1024,"messages":[{"role":"user","content":"你好"}]}'`,
        },
      ],
      notes: [],
    },
  ]
}
