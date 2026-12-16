// 更新演示站用的目录快照 web/src/demo/catalog.json：从运行中的 codex2api 取上游的模型目录（含上下文窗口）、
// 价格表和可选模型名。这些都是公开信息；不取账号、Key、代理、用量，写入前还会自检。
//
// 用法（服务里要有已同步的启用账号）：
//   CODEX2API_ADMIN_PASSWORD=<口令> node scripts/demo-catalog.mjs [http://127.0.0.1:8251]
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const base = (process.argv[2] ?? 'http://127.0.0.1:8251').replace(/\/$/, '') + '/api/admin'
const password = process.env.CODEX2API_ADMIN_PASSWORD
if (!password) {
  console.error('先设置 CODEX2API_ADMIN_PASSWORD')
  process.exit(1)
}
const get = async (p) => {
  const res = await fetch(base + p, { headers: { 'X-Admin-Password': password } })
  if (!res.ok) throw new Error(`${p}: HTTP ${res.status}`)
  return res.json()
}

const accounts = await get('/accounts')
const source = accounts.accounts.find((a) => a.status === 'enabled' && a.models?.length)
if (!source) throw new Error('没有已同步的启用账号，取不到模型目录')
const prices = await get('/prices')
const catalog = {
  // 只留界面用到的字段；额度、套餐由演示后端按每个演示账号生成。
  models: source.models.map((m) => ({
    id: m.id, name: m.name, max_input_tokens: m.max_input_tokens, max_output_tokens: m.max_output_tokens,
    ...(m.efforts?.length ? { efforts: m.efforts } : {}),
  })),
  // 价格只留官方价：手动价（含按其他模型计价）是这台服务自己的设置，演示后端另有自己的。
  prices: {
    status: prices.status,
    auto_sync: prices.auto_sync,
    models: prices.models.map((r) => ({ ...r, manual: null, ref: null })),
    targets: prices.targets,
  },
  model_names: await get('/models'),
}

const text = JSON.stringify(catalog)
for (const bad of ['@', 'ksk_', 'proxy', 'machine']) {
  if (text.includes(bad)) throw new Error(`快照里出现了不该有的内容：${bad}`)
}
const out = path.join(path.dirname(fileURLToPath(import.meta.url)), '../web/src/demo/catalog.json')
fs.writeFileSync(out, JSON.stringify(catalog, null, 2) + '\n')
console.log(`已更新 ${out}：模型 ${catalog.models.length}，价格 ${catalog.prices.models.length} 行`)
