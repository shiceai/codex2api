<p align="center">
  <img src="docs/assets/logo.svg" width="96" height="96" alt="Codex2API">
</p>

<h1 align="center">Codex2API</h1>

<p align="center"><strong>把 Codex 账号池变成可调度、可观测的 OpenAI、Anthropic 兼容 API 网关</strong></p>

<p align="center">
  <a href="https://github.com/shiceai/codex2api/releases/latest"><img src="https://img.shields.io/github/v/release/shiceai/codex2api?style=flat-square" alt="Latest release"></a>
  <a href="https://github.com/shiceai/codex2api/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/shiceai/codex2api/ci.yml?branch=main&style=flat-square&label=CI" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/shiceai/codex2api?style=flat-square" alt="License"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/shiceai/codex2api?style=flat-square&logo=go&logoColor=white" alt="Go version">
  <img src="https://img.shields.io/github/package-json/dependency-version/shiceai/codex2api/vue?filename=web%2Fpackage.json&style=flat-square&logo=vuedotjs&logoColor=white&label=Vue" alt="Vue version">
  <a href="https://github.com/shiceai/codex2api/pkgs/container/codex2api"><img src="https://img.shields.io/badge/Docker-ghcr.io-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker image"></a>
  <img src="https://img.shields.io/badge/API-OpenAI%20%7C%20Anthropic-3941FF?style=flat-square" alt="API: OpenAI Responses, OpenAI Chat Completions, Anthropic Messages">
</p>

<p align="center"><a href="https://codex2api.pages.dev"><strong>在线演示</strong></a>（口令 <code>demo</code>，数据是模拟的）</p>

<p align="center">简体中文 | <a href="README_EN.md">English</a></p>

管理多个 Codex 账号（ChatGPT 账号的 Codex 额度），负责选号、冷却恢复、失败换号和额度避让，对外提供 OpenAI Responses
（也能用 WebSocket 连）、Chat Completions、Anthropic Messages 和生图（OpenAI Images）接口，Codex CLI、Claude Code、
OpenAI SDK 等客户端可以直接接入；用量按 OpenAI 官方价估算费用，自带管理端。和 [AGY2API](https://github.com/shiceai/agy2api)、
[Kiro2API](https://github.com/shiceai/kiro2api) 同系列，管理端和部署方式一致。

> **风险提示**：本项目经 ChatGPT 账号访问 OpenAI 的 Codex 接口，这种用法可能违反 OpenAI 的服务条款，
> 账号可能被限制或封禁。仅供学习和技术研究，风险自负。

## 特点

- **和官方 Codex CLI 一致的请求**：TLS 握手按官方 CLI 在 Linux、Windows、macOS 上实抓的原始 ClientHello 复刻，JA4 和
  官方一致，有离线回归测试锁住；HTTP/1.1 请求头的名字、大小写和顺序，WebSocket 握手、请求体压缩和 Cookie 也照实抓，
  连接的用法和官方相同；客户端版本跟着官方正式版走，新版本先由定时任务离线实抓、核对请求形态没变才换用。细节和核对方法
  见[请求形态](docs/api.md#请求形态)
- **Codex CLI 原样接入**：客户端和上游两边都能走 WebSocket，只发新增的对话；预热、模型目录、生图工具、子代理都能用，
  子代理跟着主对话的账号
- **按失败原因处理的号池**：过载时同号退避重试，限流和额度用完按恢复时间冷却，令牌被拒先刷新再判失效，内容被拦、
  上下文超长直接回给客户端、不换号；同一对话优先用同一账号，额度快用完的账号自动让开
- **三种接口加生图**：OpenAI Responses、Chat Completions、Anthropic Messages 和 OpenAI Images 共用一个号池
- **每次调用都看得清**：各阶段耗时、上游连接（新建还是复用、发完整对话还是只发新增）、按官方价估的费用和失败原因；
  账号出问题、额度快用完时发告警，管理端一键升级

## 功能

### 接口

- **OpenAI Responses**：`/v1/responses`（流式和非流式），也能用 WebSocket 连（Codex CLI 的 `supports_websockets`），
  支持预热和增量续接；Codex CLI 能直接取网关的模型目录（`model_catalog_url`），按上游原样的模型能力运行；支持 OpenAI 的
  视频理解（`video_read` 工具，调用方读视频、交回画面和音频）
- **Chat Completions 和 Anthropic Messages**：转成 Responses 发给上游，支持工具调用、图片、文件、思考和结构化输出；
  Anthropic 的思考强度和预算换成上游的推理档位，思考块带签名往返，另有 `count_tokens`；多轮对话由网关补回上一轮的推理
- **生图**：`/v1/images/generations` 和 `/v1/images/edits`（JSON 或 multipart 表单），只派给能生图的付费账号，模型列表
  列出官方的图片模型；Codex CLI 的生图工具经网关可用，生图跟着对话用同一账号

### 账号和调度

- **账号接入**：在管理端用 ChatGPT 账号登录添加（也能重新授权）；或粘贴 `auth.json`、令牌、别的网关导出的账号文件批量导入，
  文件里指定的代理自动绑定；令牌到期前 1 天自动续期
- **客户端画像和会话标识**：画像可选 Linux、Windows、macOS 上的官方 CLI（TLS 握手和 `User-Agent` 随之改变），设一个默认值，
  单个账号可以另选；会话类标识按账号换成专用的值，号池里的账号不会因为同一个会话被关联起来
- **号池调度**：轮询、智能打分或重置优先选号，失败自动换号，上游过载或连不上时先同号重试；按额度窗口（5 小时、每周）避让快用完的
  账号，可以给窗口设用量上限；同一对话优先用同一账号（认会话头、`prompt_cache_key`，都没有时按对话开头的内容；Codex 的子代理跟着主对话）；
  每个账号有并发上限（每个套餐分别设默认值）；自动清理历史里上游认不出的推理条目，换过来源的旧对话不会一直报错
- **额度和订阅**：显示各账号的额度窗口和重置时间，生成响应里带的额度随请求更新；窗口重置后或按定时开窗，让额度早点开始计时；
  显示订阅到期时间，到期前提醒；显示账号的额度重置卡，可在额度弹窗里使用，也可在长周期额度用完或卡快到期时自动使用；
  套餐额度用完的账号默认到重置为止不再使用，可按账号打开点数续用，扣账号的付费点数接着用；
  按额度用量和网关用量预测账号每周、每月大概能跑多少 Token、值多少费用
- **降低风控**：可选新号预热（逐步放量）、封禁保护（有账号被停用后整个号池暂停一段时间）；每个账号绑定固定的出口代理
  （http、https、socks5），测试出口和到上游的延迟，连不上时自动重测到恢复，统计每个代理的上下行流量（可设每月的重置日，也可手动重置）；
  Codex 客户端上报的时区按账号出口改写（代理的时区自动测出，也可手动指定）；
  可选去掉 Codex 客户端上报的工作区 Git 信息（仓库路径、远端地址、提交）
- **降智检测**：在账号页给账号发同一道测试题（内置社区常用的糖果题，可以加自定义题），按答对率和推理是否明显偏短标出
  疑似降智的账号，保留每个账号最近的答题记录
- **API Key**：到期时间、Token 上限、并发和每分钟请求数、允许的模型、可用的账号分组

### 用量和运维

- **概览**：今日请求、Token、费用和较昨日的涨跌；今日可用率、平均首字和平均速率（每 15 分钟、每个账号、每个模型也有）；
  每小时的请求、Token 和耗时趋势，号池状态，各账号和各模型的用量（不含账号页发起的检测）
- **用量和费用**：按时间范围（今日、昨日、近几天）和筛选条件统计请求、Token 和费用；每次调用的明细：按 OpenAI 官方价
  估算的费用（服务档位、长上下文、缓存读写、联网搜索）、可选的下游计费、各阶段耗时和上游连接；失败的请求标出错误来自
  上游还是网关自己，附请求摘要和上游原始错误；生图请求记下尺寸、质量、张数等参数
- **告警通知**：账号被停用、凭据失效、没有可用账号、请求被换成其他模型、额度快用完、订阅快到期、自动用了重置卡、号池暂停、代理测试失败、磁盘空间不足等发到
  通用 Webhook、钉钉、飞书、企业微信或 Telegram
- **运维**：体检逐项指出要处理的问题，后台任务的运行结果，进程和主机的指标，磁盘和数据库的占用
- **管理端**：桌面和手机都能用，支持浅色和深色；管理口令防爆破、IP 白名单
- **在线升级**：管理端一键升级到新的正式版，Docker 容器重建后照样是新版本

## 架构

```mermaid
flowchart LR
    codex["Codex CLI 等<br/>Responses 客户端"] -->|Responses · WebSocket| auth
    openai["OpenAI SDK 等"] -->|Chat Completions| auth
    claude["Claude Code 等<br/>Anthropic 客户端"] -->|Anthropic Messages| auth
    subgraph gw["Codex2API"]
        auth["API Key 鉴权与限额"] --> pool["号池调度<br/>冷却 · 换号 · 额度避让"]
        pool -.-> usage["用量与费用"]
        admin["管理端"] -.->|账号 · Key · 代理| pool
    end
    pool -->|每个账号固定出口代理| upstream["Codex<br/>（ChatGPT 后端）"]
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

打开 `http://127.0.0.1:8251`，用管理口令登录，在"账号"页添加账号（登录添加或粘贴凭据），在"密钥"页新建 API Key，
然后调用（管理端"接入"页给出填好地址的配置，可直接复制）：

```bash
curl http://127.0.0.1:8251/v1/responses \
  -H "Authorization: Bearer codex-xxxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.6-luna","input":"你好"}'
```

模型名以账号的模型目录为准（"账号"页的详情、`/v1/models`）。上公网前请看[部署说明](docs/deploy.md)：HTTPS 反向代理
（WebSocket 要转发升级请求）、管理端访问限制、备份和升级、卸载，以及手动部署方式。各接口的细节和用量口径见
[接口说明](docs/api.md)。

## 在 Codex 中使用

把管理端新建的 Key 放进环境变量 `CODEX2API_KEY`，再在 `~/.codex/config.toml` 里加一个服务商：

```toml
model = "gpt-5.6-luna"
model_provider = "codex2api"

[model_providers.codex2api]
name = "Codex2API"
base_url = "http://127.0.0.1:8251/v1"
env_key = "CODEX2API_KEY"
wire_api = "responses"
supports_websockets = true
model_catalog_url = "http://127.0.0.1:8251/v1/models"

[model_providers.codex2api.capabilities]
remote_compaction = "v2"

[model_providers.codex2api.http_headers]
X-OpenAI-Actor-Authorization = "proxy-managed"
```

- `supports_websockets = true` 时 CLI 经 WebSocket 连网关，同一会话复用连接、只发新增的内容；不写时每个请求单独 POST。
  经反向代理时要转发 WebSocket 的升级请求，见[部署说明](docs/deploy.md#反向代理)。
- `model_catalog_url` 让 CLI 用网关的模型目录（模型能力、推理档位都和上游一致）；不写时 CLI 用内置的元数据。
- `remote_compaction = "v2"` 让长会话由上游压缩（和直连官方一样，保留加密的上下文）；不写时 CLI 在本地把历史换成一段
  文字摘要，细节丢得多。
- 思考强度跟 `model_reasoning_effort`，模型不支持的档位按最近的一档；同一会话的请求优先用同一账号。
- `http_headers` 里的这个头让 CLI 开启生图工具（不带时 CLI 不提供生图）；生图派给号池里的付费账号，消耗它们的额度。

## 在 Claude Code 中使用

Claude Code 默认发 `claude-*` 模型名，先在管理端"设置 → 模型 → 模型别名"里加一条规则映射到号池里的模型
（如 `claude-* => gpt-5.6-luna`），再用新建的 API Key 启动：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8251
export ANTHROPIC_AUTH_TOKEN=codex-xxxxx
claude
```

- Key 要放在 `ANTHROPIC_AUTH_TOKEN`：放在 `ANTHROPIC_API_KEY` 时，没登录过的 Claude Code 会提示 Not logged in。
- 也可以不加别名，用 `ANTHROPIC_MODEL` 等环境变量直接写号池里的模型名。
- 思考强度和思考预算换成上游的推理档位，模型不支持的档位按最近的一档；WebSearch 转成上游的联网搜索，
  其它服务端工具上游没有，会被去掉。

## 用 OpenAI SDK 接入

Base URL 填接口地址加 `/v1`，API Key 填管理端新建的 Key：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8251/v1", api_key="codex-xxxxx")
resp = client.responses.create(model="gpt-5.6-luna", input="你好")
print(resp.output_text)
```

- Chat Completions（`client.chat.completions.create`）也能用：思考强度用 `reasoning_effort`（模型不支持的档位按最近的一档），
  思考摘要在 `reasoning_content`；转换规则见[接口说明](docs/api.md#openai-chat-completions)。
- Responses 只支持无状态的用法：每轮带上完整对话（`store: false`），经 WebSocket 连接时可以用 `previous_response_id`
  接着这条连接上的上一个响应。
- `max_output_tokens`、`temperature` 等参数上游不收，不生效；同一对话带同一个 `prompt_cache_key` 时优先用同一账号。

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
| `CODEX2API_UPDATE` | 在线升级：每天和打开管理端时查新版本；`off` 关闭 | 开启 |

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
