# 更新日志

格式：每个版本一节（`## vX.Y.Z - YYYY-MM-DD`），按"功能""改动""修复""升级说明"分小节，写给使用者看。

## v1.1.0 - 2026-12-14

### 功能

- **客户端版本核对后自动更新。** 官方 Codex CLI 发布新版本后，确认请求形态和当前一致才换用新的版本号，运行中的网关每小时拉取一次，不用等发版；`CODEX2API_CLIENT_VERSIONS=off` 可关闭，只用程序自带的版本。
- **客户端版本落后提醒。** 运维页体检新增"客户端版本"，声明的版本落后官方最新版超过 3 天时提示在线升级。

### 升级说明

- **版本核对表从 GitHub 拉取。** 连不上 `raw.githubusercontent.com` 时沿用程序自带的版本，也可以用 `CODEX2API_CLIENT_VERSIONS_URL` 指向自己的镜像。

## v1.0.0 - 2026-12-14

首个正式版。

### 功能

- **三种接口。** OpenAI Responses（`/v1/responses`，流式和非流式，也能用 WebSocket 连）、Chat Completions 和 Anthropic Messages（含 `count_tokens`），Codex CLI、Claude Code、OpenAI SDK 等客户端可以直接接入。
- **Codex CLI 原样运行。** 经 WebSocket 连接时同一会话复用连接、只发新增的内容；可以直接取网关的模型目录，模型能力和推理档位和上游一致。
- **生图。** `/v1/images/generations` 和 `/v1/images/edits`（JSON 或 multipart 表单）只派给能生图的付费账号，用量和费用按图片单价记，模型列表列出官方的图片模型；Codex CLI 的服务商配置加上 `X-OpenAI-Actor-Authorization = "proxy-managed"` 请求头后，生图工具经网关可用，生图跟着对话用同一账号。
- **Chat Completions 和 Anthropic Messages 的转换。** 支持工具调用、图片、文件、思考和结构化输出；Anthropic 的思考强度和预算换成上游的推理档位，Claude Code 的联网搜索可用。
- **账号接入。** 在管理端用 ChatGPT 账号登录添加，或粘贴 `auth.json`、令牌、别的网关导出的账号文件批量导入；令牌到期前自动刷新，凭据失效时自动停用。
- **号池调度。** 轮询、智能打分或重置优先选号，失败自动换号（内容被拦、上下文超长不换号），按额度窗口避让快用完的账号，同一对话（含 Codex 的子代理）优先用同一账号，每个账号有并发上限。
- **额度和订阅。** 显示各账号的 5 小时和每周额度（窗口重置后随即更新）、重置时间和订阅到期时间，到期前提醒；窗口重置后或按定时开窗；账号的额度重置卡可在额度弹窗里查看和使用，也可在长周期额度用完或卡快到期时自动使用；额度弹窗里预测账号每周、每月大概能跑多少 Token、值多少费用。
- **降低风控。** 请求按官方 Codex CLI 的样子发，TLS 握手和请求头的写法、顺序都和官方一致；可选新号预热和封禁保护；每个账号绑定固定的出口代理，可测试出口和到上游的延迟。
- **时区按出口改写。** Codex 客户端上报的本机时区换成账号出口的时区；代理的时区测试时自动取得，也可手动指定，直连的账号用设置里的默认时区。
- **客户端画像。** 网关可以扮成 Linux、Windows 或 macOS 上的官方 Codex CLI，在设置里选默认画像，单个账号可以另选，两处都能看到发出的 User-Agent。
- **API Key。** 支持到期时间、Token 上限、并发和每分钟请求数、允许的模型和可用的账号分组。
- **用量和费用。** 按 OpenAI 官方价估算费用（服务档位、长上下文、缓存读写、联网搜索），可设下游计费；每次调用可查看各阶段耗时、上游连接和失败原因。
- **告警通知。** 账号被停用、凭据失效、没有可用账号、额度快用完、订阅快到期、号池暂停等发到 Webhook、钉钉、飞书、企业微信或 Telegram。
- **管理端。** 概览、账号、密钥、代理、用量、设置、运维和接入指南，桌面和手机都能用，支持浅色和深色。
- **在线升级。** 一键升级到新的正式版，自动校验并备份数据库，启动失败时自动回退；`CODEX2API_UPDATE=off` 可关闭。

### 部署

- **一键安装。** `curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | sudo bash`，默认安装为 systemd 服务，只监听本机 8251 端口；加 `--docker` 使用 Docker 部署，`--uninstall` 卸载。
- **二进制包。** 下载对应平台的压缩包，用 `SHA256SUMS.txt` 校验，或运行 `gh attestation verify <压缩包> -R shiceai/codex2api` 核验来源。
- **容器镜像。** `ghcr.io/shiceai/codex2api:1.0.0`，支持 linux/amd64 和 linux/arm64。
- 部署步骤见包内的 `deploy.md`，使用前请先阅读 README 中的风险提示。
