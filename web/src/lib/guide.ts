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
  snippets: Snippet[]
  notes: string[] // 要点，最多三条
}

// buildClients 按接口地址、Key、模型生成各客户端的示例。base 不带结尾的 /。入站接口目前只有 OpenAI Responses。
export function buildClients(base: string, key: string, model: string): GuideClient[] {
  const k = key || keyPlaceholder
  return [
    {
      id: 'codex',
      label: 'Codex',
      intro: '把 Key 放进环境变量 CODEX2API_KEY，再在 ~/.codex/config.toml 里加一个服务商。',
      snippets: [
        { label: 'bash / zsh', code: `export CODEX2API_KEY=${k}` },
        {
          label: '~/.codex/config.toml',
          code: `model = "${model}"\nmodel_provider = "codex2api"\n\n[model_providers.codex2api]\nname = "Codex2API"\nbase_url = "${base}/v1"\nenv_key = "CODEX2API_KEY"\nwire_api = "responses"`,
        },
      ],
      notes: ['思考强度跟 model_reasoning_effort，原样交给上游。'],
    },
    {
      id: 'openai',
      label: 'OpenAI SDK',
      intro: 'Base URL 填接口地址加 /v1，API Key 填你的 Key，用 Responses 接口。',
      snippets: [
        {
          label: 'Python',
          code: `from openai import OpenAI\n\nclient = OpenAI(base_url="${base}/v1", api_key="${k}")\nresp = client.responses.create(\n    model="${model}",\n    input="你好",\n)\nprint(resp.output_text)`,
        },
      ],
      notes: [
        '要思考时传 reasoning={"effort": "high"}。',
        '客户端用的模型名不在号池里时，在"设置 → 模型 → 模型别名"里加规则映射。',
      ],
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
      ],
      notes: [],
    },
  ]
}
