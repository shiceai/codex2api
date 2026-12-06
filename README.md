<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <img src="docs/assets/logo.svg" width="96" height="96" alt="Codex2API">
  </picture>
</p>

<h1 align="center">Codex2API</h1>

<p align="center"><strong>把 Kiro 账号池变成可调度、可观测的 Anthropic、OpenAI、Gemini 兼容 API 网关</strong></p>

<p align="center">
  <a href="https://github.com/shiceai/codex2api/releases/latest"><img src="https://img.shields.io/github/v/release/shiceai/codex2api?style=flat-square" alt="Latest release"></a>
  <a href="https://github.com/shiceai/codex2api/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/shiceai/codex2api/ci.yml?branch=main&style=flat-square&label=CI" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/shiceai/codex2api?style=flat-square" alt="License"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/shiceai/codex2api?style=flat-square&logo=go&logoColor=white" alt="Go version">
  <img src="https://img.shields.io/github/package-json/dependency-version/shiceai/codex2api/vue?filename=web%2Fpackage.json&style=flat-square&logo=vuedotjs&logoColor=white&label=Vue" alt="Vue version">
  <a href="https://github.com/shiceai/codex2api/pkgs/container/codex2api"><img src="https://img.shields.io/badge/Docker-ghcr.io-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker image"></a>
  <img src="https://img.shields.io/badge/API-Anthropic%20%7C%20OpenAI%20%7C%20Gemini-D97757?style=flat-square" alt="API: Anthropic Messages, OpenAI Chat Completions, OpenAI Responses, Gemini">
</p>

<p align="center"><a href="https://codex2api.pages.dev"><strong>在线演示</strong></a>（口令 <code>demo</code>，数据是模拟的）</p>

<p align="center">简体中文 | <a href="README_EN.md">English</a></p>

管理多个 Kiro 账号（Kiro API Key），负责选号、冷却恢复、失败换号和额度避让，对外提供 Anthropic Messages、
OpenAI Chat Completions、Responses 和 Gemini 接口，Claude Code、Codex、OpenAI SDK、Gemini SDK 等客户端可以直接接入；用量按官方口径记录和报给下游，自带管理端。

> **风险提示**：本项目经 Kiro 账号访问 AWS 的 Kiro / Amazon Q 接口，这种用法可能违反 Kiro 的服务条款，
> 账号可能被限制或封禁。仅供学习和技术研究，风险自负。

## 功能

- **Anthropic 接口**：`/v1/messages`（流式和非流式）、`count_tokens` 和模型列表，支持工具调用、图片和思考（签名原样往返）；
  Claude Code 发来的官方模型名自动对应到号池里的模型
- **OpenAI 接口**：`/v1/chat/completions` 和 `/v1/responses`（流式和非流式），支持工具调用、图片和思考，模型列表按请求头
  自动返回 OpenAI 格式；Responses 接口可接 Codex（无状态，命名空间工具、自定义工具、思考签名都能往返）
- **Gemini 接口**：`generateContent`、`streamGenerateContent`、`countTokens` 和模型列表（`/v1beta`、`/v1` 都行），支持函数调用、
  图片和思考（签名随历史往返），Google Gen AI SDK 可以直接接入
- **远程图片**：可选由网关下载请求里的图片地址再交给 Kiro（Kiro 只收图片数据），只连公网地址，各接口通用
- **按官方口径报用量**：输入 token 扣掉 Kiro 自带的系统提示（按模型自动测量）；按官方规则模拟提示缓存，报缓存读取和写入，
  下游按官方价计费时长会话的费用不会虚高；可选按 credit 对齐，让下游按固定倍率计费时输入为主的请求都等于 credit 成本
- **号池调度**：轮询、智能打分或重置优先选号，按账号和模型冷却，失败自动换号，credit 快用完的账号避让，同一对话优先用同一账号
  （认 Claude Code 的会话、`X-Session-Id` 和 `prompt_cache_key`），每个账号有并发上限（按套餐档次分别设默认值）
- **账号管理**：粘贴或拖入 Kiro API Key 批量导入，导入时先查额度和模型目录确认能用；显示 credit 用量（套餐、试用、奖励）和重置时间，
  Key 失效、账号被停用时自动停用，可单独检测，一键检测被停用的账号是否恢复
- **降低风控**：每个 Key 固定机器标识，声明的客户端版本随 Kiro 官方发布自动跟进；可选新号预热（逐步放量）和请求节奏；
  可选封禁保护：有账号被停用后整个号池暂停一段时间
- **出口代理**：每个账号绑定固定的出口代理（http、https、socks5），测试出口和到 Kiro 的延迟
- **API Key**：到期时间、Token 上限、允许的模型、可用的账号分组
- **概览**：今日请求、Token、官方价费用、credit 和较昨日的涨跌；每小时的请求、Token 和耗时趋势，号池状态，各账号和各模型的用量
- **用量和费用**：每次调用的明细：按官方价估算的费用（含缓存读写）、上游实际扣的 credit 和折合的美元、可选的下游计费；
  失败的请求标出错误来自上游还是网关自己，附请求摘要和上游原始错误，可选保存正文排查；回复被截断、拒答的标出结束原因
- **告警通知**：账号被停用、Key 失效、没有可用账号、额度快用完、号池暂停、代理测试失败、磁盘空间不足等发到通用 Webhook、钉钉、飞书、
  企业微信或 Telegram
- **运维**：体检逐项指出要处理的问题，后台任务的运行结果，进程和主机的指标，磁盘和数据库的占用
- **管理端**：桌面和手机都能用，支持浅色和深色；管理口令防爆破、IP 白名单
- **在线升级**：管理端一键升级到新的正式版，Docker 容器重建后照样是新版本

## 架构

```mermaid
flowchart LR
    claude["Claude Code 等<br/>Anthropic 客户端"] -->|Anthropic Messages| auth
    openai["Codex、OpenAI SDK 等<br/>OpenAI 客户端"] -->|Chat Completions · Responses| auth
    gemini["Gemini SDK 等<br/>Gemini 客户端"] -->|generateContent| auth
    subgraph gw["Codex2API"]
        auth["API Key 鉴权与限额"] --> pool["号池调度<br/>冷却 · 换号 · 额度避让"]
        pool -.-> usage["用量与费用<br/>系统提示扣除 · 缓存模拟"]
        admin["管理端"] -.->|账号 · Key · 代理| pool
    end
    pool -->|每个账号固定出口代理| kiro["Kiro<br/>（AWS）"]
```

## 快速开始

一键安装（Linux，装成 systemd 服务，自动生成管理口令；再运行一次就是升级）。程序、配置和数据都放在当前目录下新建的
`codex2api` 目录里，`--dir` 可以指定别处：

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | sudo bash
```

用 Docker（镜像支持 linux/amd64、linux/arm64），同样放在当前目录下的 `codex2api` 目录里：

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | bash -s -- --docker
```

脚本会下载并校验 SHA256，`--help` 查看全部选项（指定版本、监听地址、卸载等）。

打开 `http://127.0.0.1:8251`，用管理口令登录，在"账号"页添加 Kiro API Key，在"密钥"页新建 API Key，然后调用
（管理端"接入"页给出填好地址的配置，可直接复制）：

```bash
curl http://127.0.0.1:8251/v1/messages \
  -H "x-api-key: codex-xxxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-sonnet-5-5","max_tokens":1024,"messages":[{"role":"user","content":"你好"}]}'
```

上公网前请看[部署说明](docs/deploy.md)：HTTPS 反向代理、管理端访问限制、备份和升级、卸载，以及手动部署方式。
各接口的细节和用量口径见[接口说明](docs/api.md)。

## 在 Claude Code 中使用

在管理端"密钥"页新建一个 API Key，然后：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8251
export ANTHROPIC_AUTH_TOKEN=codex-xxxxx
claude
```

- Key 要放在 `ANTHROPIC_AUTH_TOKEN`：放在 `ANTHROPIC_API_KEY` 时，没登录过的 Claude Code 会提示 Not logged in。
- Claude Code 发来的模型名（如 `claude-sonnet-5-5`）自动对应到号池里的模型，不用加别名；要用别的模型：`claude --model claude-opus-5-5`。
- 思考照官方：客户端没要求时，Opus 4.7、Sonnet 5 及以后的模型只回签名，不回思考文字（可在"设置 → 请求处理"里改成总是回）；签名原样往返。
- WebSearch 走 Kiro 的搜索接口，不扣 credit，用量按官方价另加每次 $0.01 的搜索费；其它服务端工具（如 WebFetch）暂不支持。
- 用量里的缓存读写按官方规则模拟（Kiro 不报这两项），可在"设置 → 价格 → 用量口径"里关掉。

## 在 Codex 中使用

把管理端新建的 Key 放进环境变量 `CODEX2API_KEY`，再在 `~/.codex/config.toml` 里加一个服务商：

```toml
model = "claude-sonnet-5-5"
model_provider = "codex2api"

[model_providers.codex2api]
name = "Codex2API"
base_url = "http://127.0.0.1:8251/v1"
env_key = "CODEX2API_KEY"
wire_api = "responses"
```

- Codex 不认识 Claude 模型名，启动时提示 "Model metadata ... not found"，不影响使用；这时 Codex 不提供 `apply_patch`，
  改文件走命令行。号池里 Codex 认识的 GPT 模型（如 `gpt-5.6-terra`）按官方的工具集运行。
- 思考强度跟 Codex 的 `model_reasoning_effort`（默认 medium），思考摘要照常显示，签名在多轮之间往返。
- 同一会话的请求优先用同一账号（按 Codex 的会话 ID 认）；Codex 的内置网页搜索（`web_search`）上游没有对应，会被去掉。

## 用 OpenAI SDK 接入

Base URL 填接口地址加 `/v1`，API Key 填管理端新建的 Key：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8251/v1", api_key="codex-xxxxx")
resp = client.chat.completions.create(
    model="claude-sonnet-5-5",
    messages=[{"role": "user", "content": "你好"}],
)
print(resp.choices[0].message.content)
```

- 要思考时传 `reasoning_effort`（如 `high`），思考内容在 `reasoning_content` 字段；历史里的思考不回传上游。
- `temperature`、`stop`、结构化输出（`response_format`）等参数上游不支持，会被忽略；转换规则见[接口说明](docs/api.md#openai-chat-completions)。
- 同一对话带同一个 `prompt_cache_key` 时优先用同一账号；缓存读写按 OpenAI 的自动缓存模拟。
- 也可以用 Responses 接口（`client.responses.create`）：只支持无状态的用法，每轮带上完整对话，不支持 `previous_response_id`；
  见[接口说明](docs/api.md#openai-responses)。

## 用 Gemini SDK 接入

Base URL 填接口地址（不加路径），API Key 填管理端新建的 Key：

```python
from google import genai

client = genai.Client(api_key="codex-xxxxx", http_options={"base_url": "http://127.0.0.1:8251"})
resp = client.models.generate_content(model="claude-sonnet-5-5", contents="你好")
print(resp.text)
```

- 要思考时在 `config` 里设 `thinking_config`（`thinking_level` 或 `thinking_budget`），`include_thoughts=True` 时返回思考摘要；
  多轮对话把模型的回复原样带回（`client.chats` 就是这样），思考签名随历史往返。
- 函数调用带 `id`，回传结果时带上；Gemini 的内置工具（Google 搜索、代码执行等）上游没有对应，会被去掉；`temperature`、
  结构化输出（`response_schema`）等参数会被忽略，见[接口说明](docs/api.md#gemini)。

## 升级

- **在线升级**：有新的正式版时，管理端侧边栏的版本号变绿并带向上箭头，点开可以看更新内容并一键升级。服务先校验发布包、
  备份数据库，再原地重启，中断几秒。新程序放在数据目录里，Docker 容器重建、systemd 重启之后都还是新版本；新版本起不来
  会自动退回原来的版本，也可以手动撤销。`CODEX2API_UPDATE=off` 关闭。
- **手动升级**：再运行一次上面的安装脚本（Docker 加 `--docker`）；自己写 compose 的执行 `docker compose pull && docker compose up -d`。

详见[部署说明](docs/deploy.md#在线升级)。

## 配置

常用的环境变量如下，写在 `.env` 里；完整列表见[部署说明](docs/deploy.md#环境变量)。

| 变量 | 说明 | 默认 |
| --- | --- | --- |
| `CODEX2API_ADMIN_PASSWORD` | 管理口令，必填 | — |
| `CODEX2API_ADDR` | 监听地址，多个用逗号分隔（如本机加 WireGuard 内网地址） | `:8251` |
| `CODEX2API_DATA_DIR` | 数据目录（数据库和加密密钥） | `./data` |
| `CODEX2API_ADMIN_ALLOW` | 只允许这些 IP 访问管理端（IP 或 CIDR，逗号分隔） | 不限 |
| `CODEX2API_TRUSTED_PROXIES` | 可信的反向代理，只认它们转发来的客户端 IP | 回环和内网地址 |
| `CODEX2API_LOG_LEVEL` | 日志级别：`debug`、`info`、`warn`、`error` | `info` |
| `CODEX2API_UPDATE` | 在线升级：每天和打开管理端时查新版本；`off` 关闭（不连 GitHub） | 开启 |

## 从源码构建

```bash
cd web && pnpm install && pnpm build && cd ..
CGO_ENABLED=0 go build -o bin/codex2api .
```

也可以用 `./scripts/build.sh`，它会一起构建前端、注入版本号，并支持交叉编译（如 `./scripts/build.sh linux/amd64`）。

## 开发

```bash
# 用内置的模拟上游，不需要真实账号；跳过管理端鉴权
CODEX2API_EMBED_MOCK=true CODEX2API_ALLOW_NO_ADMIN_AUTH=true CODEX2API_DATA_DIR=./data_dev go run .

cd web && pnpm dev       # 前端热更新，/api 和 /v1 转到 :8251
bash scripts/check.sh    # 提交前检查
```

开发约定见 [AGENTS.md](AGENTS.md)。

## 许可证

[MIT](LICENSE)
