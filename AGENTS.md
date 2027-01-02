# AGENTS.md

## 工作原则

- 先分析，再修改；修改前给出简短计划。
- 优先最小、局部且可验证的改动，不做猜测性预留。
- 遵循现有目录职责和代码风格，避免破坏性变更。
- Go `import` 非重名时不用别名。

## 项目概况

Codex2API 把多个 Codex 账号（ChatGPT 账号的 Codex 额度）组成号池，对外提供 OpenAI Responses、Chat Completions 和
Anthropic Messages 接口，自带管理端。上游是官方 Codex CLI 使用的 ChatGPT 后端接口。

**现状**：代码从 kiro2api v1.6.0 导入，Kiro 上游已拿掉，上游相关的部分收在 `internal/upstream` 接口后面。Codex 适配
（`internal/codex`）已接上：导入、令牌刷新、模型目录、额度、HTTP 和 WebSocket 请求，请求形态照官方 CLI 的实抓写，基准在 `internal/codex/client-shape.json`，代码和基准由测试绑定，新版本由流水线离线实抓核对；
通用层的测试接内置的模拟上游（`internal/mockupstream`）。入站有 Responses、Chat Completions 和 Anthropic Messages，后两种经 `internal/convert` 转成 Responses；另有生图（OpenAI Images）。

名称写法：界面（管理端、告警通知）和文档里指代产品时写 Codex2API；命令、路径、网址、仓库、程序、镜像、服务、文件名等标识符保持小写 codex2api。

### 分层

代码按三层写，以后的聚合产品以这个骨架为底，合并时只搬上游适配和入站转换：

- **通用层**（和上游无关）：HTTP 和中间件、下游 Key 和分组、号池（选号、会话粘性、冷却、并发名额、预热、全池暂停）、
  执行骨架（选号 → 取令牌 → 发请求 → 归类失败 → 冷却、换号或停用 → 记用量）、代理、用量和运维、告警通知、在线升级、前端框架。
- **上游适配**（每个上游一个包，Codex 是 `internal/codex`）：凭据和刷新、账号身份、模型目录、额度、发请求和流式解包、
  用量、失败分类。通用层经接口拿上游的差异：额度统一成额度窗口（适用的模型、剩余比例、重置时间、窗口长度），
  特有的失败种类由适配给出处理建议（停用原因、冷却时长），执行层只认通用动作。
- **入站转换**：客户端协议转成上游的中间格式（Codex 是 Responses），包按方向命名（如 `convert/chat2responses`、
  `convert/anthropic2responses`）；各入站的错误格式、流式事件、模型列表格式也在这一层。

规则：

- 通用层不写某个上游的特例（不出现 `if codex`）；需要差异时加到接口上。
- 账号表是通用列加上游私有数据的 JSON 列（凭据密文、快照），不为某个上游加专门的列。
- 通用层的改动单独提交，提交信息写明是通用改动，方便移植。

和 agy2api、kiro2api 的关系（同系列）：

- 管理端、存储、通知、运维、在线升级等通用部分保持同名同形：管理接口的路径和字段、设置键、前端组件一致。
- 通用修复三边移植：在对方仓库导出（`git format-patch -1 <提交> --stdout`），这里用 `git am -3` 打上；分层改造后套不上的
  按意思改写。这里修的通用问题也回到另外两边。有意的差异记在维护者文档里。

技术栈：Go（chi、`modernc.org/sqlite` 纯 Go 无 CGO），管理端 Vue 3 + shadcn-vue（reka-ui，Tailwind 4），构建产物 `go:embed` 进二进制。

部署说明见 `docs/deploy.md`，各接口的转换规则和限制见 `docs/api.md`。设计说明和路线图由维护者另行维护，不在本仓库。

## 目录职责

| 目录 | 职责 |
| --- | --- |
| `main.go`（根目录） | 入口：读配置、选择运行的程序（在线升级）、打开存储、启动 HTTP 服务，在线升级或撤销后原地重启 |
| `internal/config` | 环境变量配置（前缀 `CODEX2API_`） |
| `internal/cryptox` | 凭据加解密（AES-256-GCM） |
| `internal/logx` | slog 初始化，按 ctx 自动附加请求 ID |
| `internal/store` | SQLite 打开、迁移执行、DAO；数据库访问只在这里 |
| `internal/outbound` | 对上游的出网：代理地址校验、按出口（直连或代理）复用连接的控制面和数据面客户端、代理故障和"请求没发出"的错误类型（没发出的可以安全换号重发）、按代理统计流量（在到代理的连接上数收发的字节） |
| `internal/upstream` | 通用层看到的上游：适配实现的接口（凭据导入、取令牌、刷新模型目录和额度、发请求（带上客户端的请求头、对话标识、能否用 WebSocket 和最多等多久建连、客户端是不是 WebSocket、要不要去掉客户端上报的工作区 Git 信息，适配挑出要回给客户端的响应头）、失败分类，可选的登录添加（授权地址、换凭据）、凭据里指定的代理、测延迟地址、从生成响应头取额度、列出适配特有的失败分类、查官方客户端的最新版本（和声明的版本落后多久）、额度重置卡的列出和使用、付费点数（随额度给，从生成响应头取余额、认出扣点数放行的请求）、生图和改图）、额度窗口、模型目录、通用失败分类和适配的处理建议（Advice）、Responses 事件流读取（错误事件、用量、首字时间、读取节奏）和非流式收集 |
| `internal/codex` | Codex 上游适配：凭据导入（`auth.json`、token 三件套、单个令牌、PAT、别的网关导出的账号文件和里面指定的代理）、登录授权、令牌刷新和轮换、身份、套餐和订阅到期（令牌声明）、模型目录、额度窗口（含响应头里的主额度）、额度重置卡、付费点数、生图和改图（Free 不能生图）、请求体改写和发请求（HTTP 是 zstd 压缩、SSE；WebSocket 按账号和对话复用连接、增量续接，用不了时改走 HTTP）、生成请求的 Cookie、去掉 turn metadata 里的工作区 Git 信息、清理历史里上游认不出的推理条目（没有加密内容的发送前去掉，加密内容被拒时去掉后重发一次）、失败分类、客户端版本（只用核对表里请求形态和本程序一致的版本，核对表定时从仓库拉取；`clientshape` 是请求形态的归纳、基准和核对表的格式） |
| `internal/relay` | 与入站协议无关的执行层：API Key 的并发和每分钟请求数（满了排队）、选号、会话粘性（客户端的子线程跟着主对话的账号）、经上游接口取令牌（按过期时间缓存，刷新后轮换的凭据落库，上游拒绝令牌时先强制刷新再判失效）和发请求、上游失败的处理决定（按通用分类和适配建议同号退避重试、冷却、换号、停用）、调度设置、类型化错误、用量记录、失败请求的结构摘要、后台额度和模型目录刷新、窗口开窗（重置后、按 cron 定时）、按生成响应头里的额度随请求更新、额度重置卡（列出、使用后刷新额度、长周期额度用完或卡快到期时自动使用）、点数续用（按生成响应头更新点数、标出扣点数的用量，额度用完后重查点数）、额度预测（记下长周期额度窗口的读数，和用量配对估每周、每月的容量）、生图和改图（只派给能生图的账号，跟着对话的账号，额度用完只冷却生图）、账号检测、降智检测（后台让账号答题、判对错，按同一次检测的推理 Token 中位数标出偏短的回答）、告警事件（账号被停用、Key 失效、没号可用、套餐降成 Free）、封禁后全池暂停 |
| `internal/pricing` | 模型价格：同步并解析 OpenAI 官方价格页（服务档位、长上下文、两种缓存写入、联网搜索、图片模型的文字和图片单价）、按档位的手动价、内存价格表、算用量费用、补算 |
| `internal/notify` | 告警通知：通知设置（事件开关、实例名称、时区）、消息渲染（邮箱打码）、各渠道发送（通用 Webhook、钉钉加签、飞书签名、企业微信、Telegram）、后台队列（限频、重试、记录结果） |
| `internal/ops` | 运维页的数据来源：后台任务登记（各后台循环上报每次运行的结果）、进程和主机指标采样（Linux 读 `/proc` 和 cgroup，最近一小时留在内存里）、数据目录所在磁盘的容量 |
| `internal/pool` | 内存号池：启用账号快照、选号（含会话粘性的优先账号、按额度窗口剩余比例避让、额度窗口用到调度上限时暂停到重置、套餐额度用完的到重置不派（开了点数续用、点数能用的排在最后）、只用绑定代理的账号）、账号×模型冷却（落库，额度窗口恢复后提前解除）、代理故障时暂停账号、按套餐档次的每账号并发名额、新号预热 |
| `internal/convert` | 入站转换：公共部分读 Responses 的最终响应和流式事件、整理工具参数的 JSON Schema、缩短调用 ID、补回推理（按前文和回复的可见内容认出历史里的回复，换回上游的原始输出）；`chat2responses`（Chat Completions）、`anthropic2responses`（Anthropic Messages，含思考签名回放、长工具名缩短、count_tokens 估算）各自把请求转成 Responses、把结果（非流式、流式）转回；`videoread`（Responses 的视频理解：`video_read` 工具的客户端读取和函数调用互转，画面、音频照官方视频应用的样子交给模型） |
| `internal/server` | HTTP：路由、中间件（客户端 IP 只认可信反代、管理端 IP 白名单、管理口令防爆破）、API Key 鉴权缓存（含到期、允许的模型、Token 上限检查）、OpenAI Responses 入站（`/v1/responses`，取模型、流式、推理强度和会话标识，请求体原样交给执行层，带客户端读取的视频时转成函数调用、结果转回；也能升级成 WebSocket：逐个处理请求，增量续接时拼回完整对话，空闲断开、记的对话限总量、关服务时收尾）、Chat Completions 和 Anthropic Messages 入站（经转换包转成 Responses，结果转回，流式补 ping，多轮对话补回推理：记下回复的上游原始输出，按 Key 分、只在内存里）、OpenAI Images 入站（`/v1/images/generations`、`/v1/images/edits`，改图的 multipart 表单转成 JSON）、模型列表（`/v1/models`，按请求头分辨格式，OpenAI 格式另列官方的图片模型）、对话接口拒绝图片模型、按入站接口写错误、取客户端的会话标识（Claude Code 会话头、`X-Session-Id`、`prompt_cache_key`，都没有时按对话开头的内容算指纹；Codex CLI 的子代理、审查按主对话的会话认，带上自己的线程 ID）、模型别名和模型列表隐藏、管理接口（账号导入（按凭据里指定的代理绑定）、登录添加和重新授权、代理管理、测试和流量（每分钟落库，按重置日或手动重置分期）、额度重置卡、额度预测、降智检测（题库、开始和停止、答题记录）、价格和用量口径、版本与在线升级、通知渠道和号池恢复）、额度告警（按账号最紧的额度窗口）、订阅快到期提醒、把 relay 事件和代理测试、新版本检查转成告警通知、用量记录清理、运维页（体检、存储占用、后台任务（含官方客户端版本检查）、客户端版本落后、磁盘空间告警）、前端嵌入；账号变更后通知 relay 重新加载号池 |
| `internal/anthropic` | Anthropic 格式的错误响应和模型记录 |
| `internal/openai` | OpenAI 格式的入站部分：错误响应、模型记录和列表、Responses 流式中途出错时补发的 response.failed 事件 |
| `internal/upgrade` | 在线升级：查 GitHub Releases 的新版本，下载、校验、备份数据库后把新程序放进数据目录；启动时在自带的程序和数据目录里的新程序中选较新的运行，连续起不来时停用；原地重启（exec） |
| `internal/mockupstream` | 开发与测试用的模拟上游：假上游服务（Responses 事件流、生图、额度窗口、模型目录、登录授权、官方客户端版本，可按令牌编排各种错误和函数调用）和对接它的上游适配（`CODEX2API_EMBED_MOCK` 时内置运行）；通用层的测试只依赖它 |
| `ddl` | SQLite 迁移脚本，规则见 `ddl/README.md` |
| `web` | 管理端前端，构建输出到 `internal/server/webdist`；`web/src/demo` 是演示站的模拟后端 |
| `docs` | 部署说明（`deploy.md`：安装、反代、备份升级、卸载、环境变量）、接口说明（`api.md`：接口、请求转换和限制、用量和费用、失败处理、会话粘性） |
| `deploy` | 部署示例：systemd 服务、环境变量模板（Dockerfile、compose.yaml 在仓库根目录） |
| `scripts` | 构建、提交前检查、一键安装（`install.sh`，随 Release 发布）、从 CHANGELOG 取发布说明、更新演示站的目录快照、核对官方 CLI 新版本的请求形态（`refresh-client-versions.sh`，离线实抓工具在 `clientcheck`） |
| `.github/workflows` | `ci.yml`：推送到 main 和 PR 时跑 `check.sh`、前端构建和镜像构建（只构建 amd64、不推送）；`release.yml`：推送 `v*` 标签时检查（调用 `ci.yml`）、推送镜像、构建二进制包、创建 Release；`demo.yml`：部署演示站；`client-versions.yml`：每 6 小时核对官方 CLI 的新版本，请求形态和基准一致就记进核对表并提交 |
| `.github` | `dependabot.yml`：每周检查 Go、前端、Actions、镜像依赖的更新；`ISSUE_TEMPLATE`：问题反馈和功能建议表单（醒目提醒不要贴凭据）；安全策略在根目录 `SECURITY.md` |

## 开发流程

- Git 提交使用 Conventional Commits，**全部用英文**，例如 `fix(pool): restore accounts after cooldown expires`：标题用祈使句、小写开头、不加句号，正文说明改了什么、为什么。不写 `Co-Authored-By` 等合作者脚注。文档和代码注释仍用简体中文。
- 一个独立功能或修复验证通过后单独提交，不把无关改动放进同一个提交。
- 涉及表结构时先加迁移，规则见 `ddl/README.md`：文件名 `YYYYMMDD_NNN_description.sql`，已提交的迁移不得改名、修改或删除，只能追加。
- 改动影响使用方式（配置、部署、功能）时，在同一次工作中更新 README 和 `docs/deploy.md`（部署相关）或 `docs/api.md`（接口相关）的对应内容。
- README 有两份：`README.md`（简体中文，默认）和 `README_EN.md`（英文），内容保持一致，改一份时另一份一起改。
- 前端构建产物不入库：`internal/server/webdist` 只提交 `.gitkeep`，Vite 构建后会自动补回。
- 完整构建：`bash scripts/build.sh`；交叉编译传 `os/arch`，如 `bash scripts/build.sh linux/amd64`。版本号默认取 `git describe --tags --always --dirty`，注入 `main.version`。
- 发版按语义化版本打附注标签，如 `git tag -a v1.1.0`：新功能升 MINOR，只修 bug 升 PATCH；预发布用 `v1.1.0-rc.1`。
- 打标签前先在 `CHANGELOG.md` 加 `## vX.Y.Z - YYYY-MM-DD` 一节：简体中文，写给使用者看，分"功能""改动""修复""升级说明"等小节。每条一句加粗的话说清使用者能感知的变化，必要时补一句用法或影响；不写实现原理、内部机制和排查过程，语气简洁专业，不用口语；`bash scripts/release-notes.sh vX.Y.Z` 可预览发布说明。推送 `v*` 标签后 `.github/workflows/release.yml` 依次做完整检查、推送 ghcr.io 镜像（多架构）、构建 5 个平台的二进制包，并用这一节创建 Release；没有这一节时发布中止。
- 演示站：`cd web && pnpm build:demo`（`--mode demo`，输出 `web/dist-demo`）构建，管理接口由 `web/src/demo/server.ts` 在浏览器里模拟，数据只在内存里；正式构建不含模拟后端。**新增或修改管理接口时同步改模拟后端**，否则演示站对应页面会报"演示站没有模拟这个接口"；模型目录和价格表快照用 `node scripts/demo-catalog.mjs` 从运行中的服务更新。推送正式版标签时 `.github/workflows/demo.yml` 部署到 Cloudflare Pages（要配 `CLOUDFLARE_API_TOKEN`、`CLOUDFLARE_ACCOUNT_ID`）。
- 工作流里的第三方 Action 按提交 SHA 固定（注释写版本），升级时连 SHA 一起换；每个任务只给需要的权限，不引入 `GITHUB_TOKEN` 以外的密钥。

## 验证

- 提交前：`bash scripts/check.sh` 通过（gofmt、go.mod 整洁、go vet、staticcheck、go test、前端 `vue-tsc` 类型检查）。staticcheck 用 `go run` 按脚本里固定的版本运行，不进 go.mod；升级版本时改脚本里的 `STATICCHECK_VERSION`。
- 有 C 编译器时 `check.sh` 用 `-race` 跑测试（数据竞争检测需要 cgo，脚本里显式 `CGO_ENABLED=1`；正式构建仍无 CGO），没有时跑普通测试并提示跳过。Windows 可装 MinGW-w64 的 gcc；PATH 里有 gcc 后 Go 默认会开 cgo，建议 `go env -w CGO_ENABLED=0` 固定成关闭，只让 `-race` 打开。
- 前端改动：另外 `cd web && pnpm build`，确认能构建；界面改动截桌面和手机的图看效果。
- 涉及上游请求形态、号池或错误处理：用真实账号冒烟，至少覆盖非流式和流式各一次。
- 涉及用量：用真实账号核对上游给的用量（调试日志里有"上游计量"）。

## 前端约定

- 基础组件用 shadcn-vue 生成到 `web/src/components/ui/<组件>/`，源码归项目所有，可以直接改。加组件：`cd web && npx shadcn-vue@2.9.0 add <组件>`。
- `shadcn-vue add` 每次都会往 `style.css` 加 Google Fonts 远程引入，要删掉（`check.sh` 会拦）：字体用本地打包的 `@fontsource-variable/inter`，管理端要能离线使用。
- vega 风格组件里的 `data-open`、`data-checked`、`data-active`、`data-horizontal` 等简写变体靠 `style.css` 里的 `@custom-variant` 映射到 reka-ui 的 `data-state`、`data-orientation`（摘自 `shadcn-vue/dist/tailwind.css`）。新组件用到没定义的简写变体时在那里补，否则选中、展开等样式会静默失效。
- 字重只用 400 和 600：Windows 的微软雅黑没有 500，`font-medium` 在中文上退成 400，和同一行英文粗细不一致。新生成的组件里的 `font-medium` 要改掉（`check.sh` 会拦）：控件和正文用默认字重，标题用 `font-semibold`，表头靠灰色区分。
- 等宽字体只用于请求 ID、Key 前缀、凭据这类标识，模型名、项目、版本号用普通字体。
- 组件的静态属性值里不写 `//`（如 `placeholder="http://…"`、`href="https://…"`）：vue-tsc 3.3 把组件属性压成一行时会把 `//` 改成块注释，生成代码语法出错，同一模板里会冒出莫名的类型错误（如对普通常量报 `.value` 不存在）或漏查。写成脚本里的常量再 `:属性="常量"` 绑定。
- 亮暗模式：浅色、深色、跟随系统（默认），`lib/theme.ts` 的 `useTheme` 和 `ThemeToggle`（桌面在侧边栏底部，手机在顶栏）；改主题走 `setTheme`，新主题从点击处圆形展开（View Transition）。颜色用主题变量（`bg-background`、`text-muted-foreground` 等），不写死浅色值；界面改动的截图浅色、深色各看一遍。
- 界面文案短：名称说"是什么"，说明只说"效果"、最多一行（约 25 字内），和名称意思重复的不写；背景、原理、取值依据不写在页面上，放进 ⓘ（Popover，手机上也能点开）。风险提示（如"会改变模型行为"）不藏，留在对应控件的一行说明里。
- 依赖固定精确版本（不用 `^`）；pnpm 12 会拦截发布不满一天的版本，选版本时避开刚发布的。
- 布局：桌面端用 shadcn-vue `Sidebar`（inset 样式，可收起成图标栏，不放 `SidebarRail`；宽 12rem；顶部是 40px 的标志，右边两行是名称（界面上写作 Codex2API，见 `lib/brand.ts`）和版本号徽章，点开版本弹窗，有新版本时变绿带向上箭头；收起时标志缩成 32px，有新版本时右上角出绿点；底部是主题、GitHub、退出三个图标按钮，收起按钮靠右，收起时竖排、展开按钮在最下面；顶栏左侧也有收起按钮）；手机端用吸顶顶栏加底部标签栏，不用抽屉式侧边栏，有新版本时顶栏出升级图标。
- 页名只在顶栏出现一次（取自导航），内容区不放大标题；页面主操作（如"导入账号"）用 `PageActions` 放到顶栏右侧，用 `size="sm"` 按钮。有用的说明放到对应位置（卡片说明、按钮旁），复述页名的说明不写。
- 页面结构：所有页面铺满内容区，响应式排版按内容区宽度（`@container/main` 的容器查询，如 `@6xl/main:`），不按视口，侧边栏收起展开都准；设置页用 `SettingCard`（卡片头是标题、最多一句话的说明和分区操作，背景原理放 `info` 插槽、标题旁 ⓘ 点开看）装 `SettingRow`（shadcn Field，名称和一行说明在左、控件在右，放不下时控件折到下一行），卡片放进 `SettingGrid`（够宽时两列瀑布流），大块内容（模板文本框、价格表）的卡片单独占满整行；设置标签页的保存用 `UnsavedBar`（有改动才出现，琥珀色浅底停靠在内容面板底部、铺满宽度，保存成功时变浅绿，带放弃和保存、Ctrl+S 保存，并登记未保存状态，切换标签、离开页面前确认），不在页面底部放保存按钮；只有一个开关的卡片切换即保存；宽屏表格每条记录一行，主列加 `w-full` 吃掉多余宽度，其他列按内容收紧，操作列表头和按钮居中，手机上用卡片列表；表格正文 13px；分页栏在表格下方（左侧只放条数，右侧每页条数、页码、翻页按钮），每页默认 10 条；可点击筛选的值用 `FilterButton`（悬停出虚线下划线，点击筛选写在悬停说明里，不在页面上写操作提示）；互斥筛选用 `SegmentedControl`；行内图标按钮用 `IconAction`（带悬停说明，按危险程度给颜色：普通操作灰色；可恢复的如停用 `tone="warning"` 悬停变橙；不可恢复的如删除 `tone="danger"` 常驻淡红）；状态类标签用 `DotBadge`（`StatusBadge`、`HttpStatus` 基于它）；弹窗用 `BaseDialog`（标题、正文、底部按钮三段，内容多时只有正文滚动，正文超出时才出分隔线），不直接拼 `Dialog`、`DialogContent`；删除等不可恢复操作用 `useConfirm` 弹确认框；操作结果（同步、启停、删除、批量操作等）用 Toast（`lib/toast.ts`、vue-sonner，桌面右下、手机顶部），标题带上操作对象，失败的说明写可读原因，成功但列表上看不出变化的才提示成功；页面数据加载失败用内容区顶部的 `LoadError`（Alert），不在内容区放红字；批量操作用首列勾选框（表头全选，部分勾选显示横杠）加 `SelectionBar`：有勾选时顶栏进入选择模式（浅灰底，页名和页面操作收起，换成取消选择、已选数量和操作按钮），手机上操作按钮只显示图标。
## 数据与安全

- 真实凭据（refresh token、access token、导出的凭据文件）、`data/` 目录、密钥文件不得入库；
  日志不输出令牌和 Key 明文，不记 URL 查询串。
- 日志用 `log/slog`，请求链路上用带 ctx 的方法（`slog.InfoContext` 等），请求 ID 会自动带上。
- 上游请求形态（端点、请求头、客户端身份、请求体字段、传输方式）只照官方 Codex CLI 的实抓写，没有实抓依据的写法不引入；
  暂时没核对过的地方注释标"未实抓核对"。照新的实抓改了请求形态时同步改基准 `internal/codex/client-shape.json`（取 `scripts/refresh-client-versions.sh` 实抓出的 `shape.json`），测试比对代码和基准。
- 时间存 Unix 毫秒；防重复靠唯一约束加 `ON CONFLICT`，不"先查再插"。
- 热路径不读库：选号、列模型走内存号池，API Key 鉴权走内存缓存；账号或 Key 变更落库后要重新加载对应快照。
- Windows 命令行直接传中文请求体会按本地代码页编码，测试中文内容时用 UTF-8 文件作为请求体。
