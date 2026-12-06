# 接口说明

各客户端怎么接入见 [README](../README.md)，这里是接口的细节：请求怎么转换、哪些不支持、用量怎么算、失败怎么处理、
会话粘性怎么认对话。部署见[部署说明](deploy.md)。

## 接口

对外提供 Anthropic Messages、OpenAI Chat Completions、OpenAI Responses 和 Gemini 四种接口，都走同一个号池（选号、换号、
会话粘性、用量记录一样）：

- **Anthropic Messages**：Claude Code、Anthropic SDK、Cherry Studio（提供商类型选 Anthropic）等客户端可以直接接入。
  - `POST /v1/messages`：流式和非流式。
  - `POST /v1/messages/count_tokens`：本地估算（上游没有计数接口），按发给上游的转换规则数文字，不数图片。
- **OpenAI Chat Completions**：OpenAI SDK 和兼容它的客户端（Base URL 填接口地址加 `/v1`），转换规则见
  [OpenAI Chat Completions](#openai-chat-completions)。
  - `POST /v1/chat/completions`：流式和非流式。
- **OpenAI Responses**：Codex 和用 Responses 接口的客户端（Base URL 填接口地址加 `/v1`），转换规则见
  [OpenAI Responses](#openai-responses)。
  - `POST /v1/responses`：流式和非流式，只支持无状态的用法（每轮带上完整对话）。
- **Gemini**：Google Gen AI SDK（Python 的 `google-genai`、Node 的 `@google/genai`）和用 Gemini 原生接口的客户端
  （Base URL 填接口地址，不加路径），转换规则见 [Gemini](#gemini)。路径用 `/v1beta` 或 `/v1` 都行（新版 Node SDK 默认 `/v1`）。
  - `POST /v1beta/models/{模型}:generateContent`、`:streamGenerateContent`：非流式和流式。
  - `POST /v1beta/models/{模型}:countTokens`：本地估算，同 Messages 的 `count_tokens`。
- `GET /v1/models`、`GET /v1/models/{id}`：模型列表和单个模型，各接口共用。带 `anthropic-version` 或 `x-api-key` 头
  （Anthropic SDK、Claude Code 都带）时返回 Anthropic 格式，带 `x-goog-api-key` 头或查询参数 `key` 时返回 Gemini 格式，
  否则返回 OpenAI 格式；`/v1beta/models` 总是 Gemini 格式（模型名带 `models/` 前缀，带上下文和输出上限，一次全部返回）。
- API Key 放在 `x-api-key`、`Authorization: Bearer`、`x-goog-api-key` 或查询参数 `key` 里（日志不记查询串）。请求体最大 32 MiB（和官方一样），超过时返回 413，用量里记一条"请求体太大"
  （模型取请求体前面读到的部分，取不到时为空）。
- 错误按各自接口的格式返回：Anthropic 是 `{"type":"error","error":{...}}`，OpenAI（Chat Completions、Responses）是
  `{"error":{"message":...,"type":...}}`，Gemini 是 `{"error":{"code":...,"message":...,"status":...}}`。流式响应开始后
  上游再出错时，流里补一个错误事件（Anthropic 是 `error` 事件，Chat Completions 和 Gemini 是一个只有 `error` 的数据块，
  Responses 是 `response.failed` 事件），客户端据此知道回复不完整。

## 模型

- **模型列表**：号池里各账号模型目录的并集（导入账号时取一次，之后在后台定时刷新）。Claude 模型用官方写法列出
  （Kiro 目录里的 `claude-opus-5.5` 列成 `claude-opus-5-5`），其它模型用 Kiro 的 ID；按 ID 查单个模型时两种写法都行，
  返回的 `id` 是官方写法。API Key 限制了模型时只列允许的；选了可用分组时只列这些分组的账号支持的（见[账号分组](#账号分组)）。
- **隐藏模型**：管理端"设置 → 模型 → 模型列表"里每行一个完整模型名，或用 `*` 通配（如 `gpt-*`，以后上游新加的同类模型
  也一起隐藏），`#` 开头是注释，不分大小写；Claude 模型写官方写法或 Kiro 的 ID 都行。只影响模型列表，按名字查单个模型
  和调用照样可以；想让某个 Key 用不了某些模型，用 Key 的"允许的模型"。默认隐藏 `auto`：Kiro 自己挑模型回答，不是 Anthropic
  的模型名，没有官方价格，也不模拟缓存；要列出来删掉这条规则。
- 同一处打开"列出自定义别名"（默认关）后，自己加的模型别名（见下面）也会列出，排在号池模型后面，显示名就是别名
  （保留规则里的大小写）。只列不带 `*` 的、按名字调用真能用的别名：对应的模型在号池里（Key 选了分组时在这些分组的账号里）；
  和号池模型的对外 ID 或 Kiro 的 ID 相同的、被前面的规则抢先的不列。号池本来就认的名字（如带日期的 `claude-haiku-4-5-20251001`，
  见下面的"模型名"）不走规则，照它实际对应的模型列出。Key 限制了模型时按对应的模型判断，和调用时一样；隐藏规则对别名同样生效。
- **模型名**：Claude 的官方写法自动对应到号池里的模型 ID，不用加别名：带日期（`-20251001`）、`-latest`、`-thinking`
  后缀、连字符版本（`claude-sonnet-5-5`）、旧式顺序（`claude-3-5-sonnet`）都规范成 Kiro 的 `claude-sonnet-5.5` 这样的写法；
  末尾的 `[1m]`（Claude Code 的长上下文写法）也去掉。其它模型名原样交给上游。
- **模型别名**：规范化后仍不在号池目录里的名字，按"设置 → 模型 → 模型别名"里的规则映射（每行 `别名 => 目标`，可用 `*`
  通配），管理端可以试解析一个模型名。
- 用量页记客户端原来写的模型名，悬停能看到实际发给上游的模型。

## 请求的转换

请求转成 Kiro 的格式后发给账号（上游总是按事件流返回，网关按客户端要的流式或非流式转回）：

- **系统提示**：客户端的 `system` 作为对话开头的一问一答放进历史（Kiro 没有单独的系统提示字段）。对话中间的
  `role: "system"` 消息转成用 `<system-reminder>` 包住的用户消息。
- **消息**：连续同角色的消息合并；末尾连续的用户消息（如工具结果后面跟一条提醒）合并成当前消息；末尾是助手消息
  （预填、续写）时去掉它，从最后一条用户消息重新生成，Kiro 不支持续写。
- **工具**：
  - 服务端工具（如 `web_search`、`web_fetch`、`code_execution`）去掉，其它工具照常；只声明了联网搜索的请求见"联网搜索"。
  - 超过 63 字节的工具名缩短，回给客户端时还原；名字不分大小写去重；空描述用名字代替，描述最长 10000 字。
  - 参数 schema 规范成上游接受的写法：顶层是 object，去掉组合关键字和 Draft 2020-12 才有的写法。
  - 工具调用 id 不合上游要求的换成合法 id，调用和结果仍对得上。
  - 没有结果的工具调用（客户端中断）补一条"被中断"的结果；历史里对不上调用的结果去掉。
  - 历史里用过、这次没声明的工具补占位定义。
- **图片**：base64 的 JPEG、PNG、GIF、WebP，其它格式换成一句说明文字；图片地址（`url` 来源）默认也换成一句说明文字，
  打开远程图片内联后由网关下载（见下一条）。工具结果里的图片也会带上。
  原样转发、网关不缩放，限制和官方一致：单张图片的 base64 不超过 5 MB、每边不超过 8000 像素，超过时上游返回 400。
  大图由上游按官方规则缩小后计入输入（一张最多约 1,600 token），网关提前缩小也不省 token 和 credit。
- **远程图片内联**（默认关，"设置 → 请求处理 → 内联远程图片"）：Kiro 只收图片数据，打开后网关把用户消息和工具结果里的
  http(s) 图片地址下载下来，换成 base64 再发，各接口都适用。只连公网地址（内网、本机、云服务器元数据地址都拒绝，跳转后的
  地址也检查），只用 80、443 端口，直接连、不走账号绑定的代理；一次请求最多 8 个不同的地址、合计 10 MiB、20 秒内下完，
  只收 JPEG、PNG、GIF、WebP。下载失败时整个请求返回 400（错误里不带地址），用量里记为"图片链接处理失败"。客户端每轮带上
  完整对话时，历史里的图片地址每次请求都重新下载，也计入张数和大小。
- **不支持**：文档（PDF 等，换成一句说明文字）、文件 API（`file_id`）、批处理 API、结构化输出、和其它工具一起声明的联网搜索。
- **思考**：`thinking`（`adaptive`、`enabled`）或 `output_config.effort` 换成上游的思考强度：
  - 给了 `effort` 直接用；只给了 `budget_tokens` 时，≤4000 为 low、≤16000 为 medium、≤64000 为 high，更多为 xhigh。
  - 4.5、4.6 代模型不支持 xhigh，降为 high；`thinking.type` 为 `disabled` 时不带思考强度。
  - 只有支持原生思考强度的模型才思考（5 代及以后的 Claude 模型、Opus 4.6～4.8、Sonnet 4.6 等）；Sonnet 4.5、Haiku 4.5、
    Opus 4.5 这类模型不思考，网关也不用提示词模拟。Opus 4.6 只在 `adaptive` 下思考。
  - 历史里的思考块带签名回放：新模型回放已结束回合的思考，旧模型只回放当前回合的。
- **会话 ID**：发给上游的会话 ID 取 Claude Code 在 `metadata.user_id` 里带的会话；没有时按系统提示和第一条用户消息派生，
  同一对话每轮相同。
- `max_tokens` 上游不严格遵守，回复可能比要求的长；输出到上游的上限时以 `max_tokens` 结束。

## 响应

- 流式：上游第一个内容事件到了才发 `message_start`，在这之前出错时客户端什么都还没收到，网关可以换号重试。
  开始输出后客户端超过 15 秒没收到数据时，网关发一个 `ping` 事件（官方流式里也有），客户端和反代不会按空闲断开。
  客户端可能几分钟收不到数据：Kiro 把工具调用里很长的参数值生成完才一起发（模型写大文件时），不返回思考文字时思考期间
  也没有内容可发。上游太久没有数据时断开，见"失败换号与冷却"；用量详情的耗时里记上游最长空闲。
- 结束原因：正常为 `end_turn`，有工具调用为 `tool_use`，输出到上限为 `max_tokens`，上下文用满为
  `model_context_window_exceeded`，上游内容过滤为 `refusal`。结束原因连同 Kiro 的原始值记进用量详情；后三种回复不完整，
  用量页在状态码后标出"截断""上下文满""拒答"。
- 客户端没要思考时，上游给的思考内容当正文输出，签名不输出。
- 客户端要了思考时，思考块照官方回：没写 `thinking.display` 时，Opus 4.7 及以后、Sonnet 5 及以后、Fable、Mythos
  这类模型只回签名、思考文字为空，更早的模型回思考摘要；写了 `display`（`summarized`、`omitted`）就照它。
  "设置 → 请求处理 → 始终返回思考摘要"打开后总是回思考文字（默认关）。
- 省掉的思考文字按 API Key 和签名在内存里留 1 小时，客户端下一轮回传签名时网关补回，Kiro 照常回放这段思考；
  过期或重启后补不回的，那一轮不回放它，和客户端丢掉思考块时一样。
- 用量见下一节。

## OpenAI Chat Completions

请求先转成 Messages，再按上面的规则转给上游；回复转回 OpenAI 格式：

- **消息**：开头连续的 `system`、`developer` 消息作为系统提示，对话中间的转成用 `<system-reminder>` 包住的用户消息；
  `tool` 消息转成工具结果，连续的工具结果和其后的用户消息合并成一条。历史里的 `reasoning_content` 没有签名，去掉。
- **内容**：文字；`image_url` 支持 data URL（base64）和图片地址，图片地址同 Messages 的 `url` 来源（默认换成一句说明文字，
  打开远程图片内联后下载）；音频（`input_audio`）、文件（`file`）换成一句说明文字。
- **工具**：`function` 工具照转，其它类型（如内置的网页搜索）去掉；`tool_choice` 上游不收，不生效。
- **思考**：`reasoning_effort` 换成思考强度：`minimal` 按 `low`，`low`～`max` 照传，思考文字放在 `reasoning_content`
  （模型默认不返回思考文字时也返回）；`none` 关掉思考（GPT 模型照传 `none`）。不写时同 Messages 没要思考。
- **其它参数**：`max_completion_tokens`（或 `max_tokens`）同 Messages 的 `max_tokens`；`n` 只支持 1；`temperature`、
  `top_p`、`stop`、`seed`、`response_format`（结构化输出）等忽略。
- **响应**：`finish_reason` 为 `stop`（正常结束）、`tool_calls`、`length`（输出到上限、上下文用满）或 `content_filter`（拒答）。
  流式带 `stream_options.include_usage` 时最后多发一块用量，最后是 `data: [DONE]`；客户端超过 15 秒没收到数据时补一行
  SSE 注释（`: ping`），客户端按规范忽略。
- **用量**：`prompt_tokens` 是输入、缓存读取、缓存写入之和，`prompt_tokens_details.cached_tokens` 是缓存读取，
  `completion_tokens` 是输出（含思考）。口径同"用量和费用"；OpenAI 自动缓存前缀，网关按顶层的自动断点模拟。
- **会话**：`prompt_cache_key` 当作会话标识（见"会话粘性"）。

## OpenAI Responses

请求先转成 Messages，再按上面的规则转给上游；回复转回 Responses 格式。网关不保存响应，只支持无状态的用法：

- **不支持**：`previous_response_id`、`conversation`、`background`、`item_reference` 和文件 API（`file_id` 图片）返回 400，
  客户端每轮带上完整对话（Codex 就是这样，`store: false`）；响应里的 `store` 总是 `false`。
- **消息**：`instructions` 和开头连续的 `system`、`developer` 消息作为系统提示，对话中间的转成用 `<system-reminder>` 包住的
  用户消息（同 Chat Completions）。
- **内容**：文字；`input_image` 支持 data URL 和图片地址（图片地址同 Chat Completions）；`input_file` 换成一句说明文字。
- **工具**：顶层的 `tools` 和 `input` 里的 `additional_tools` 条目（Codex 对它认识的 GPT 模型这样发）都认。`function` 照转；
  `namespace` 里的函数展开成"命名空间__函数名"（默认命名空间 `functions` 里的就是顶层工具），`custom` 工具（如 Codex 的
  `apply_patch`、代码模式的 `exec`）转成只有一个文本参数的函数，回给客户端时还原（`function_call` 带 `namespace`，或
  `custom_tool_call`）。内置工具（`web_search`、`file_search` 等）和它们的调用记录去掉；`tool_choice` 不生效。
- **思考**：`reasoning.effort` 同 Chat Completions 的 `reasoning_effort`，思考文字放在 `reasoning` 条目的 `summary` 里
  （要了思考就返回，不看 `reasoning.summary`）。`include` 里有 `reasoning.encrypted_content` 时签名放进 `encrypted_content`，
  下一轮带回后上游照常回放这段思考；没有签名的 `reasoning` 条目去掉。
- **其它参数**：`max_output_tokens` 同 Messages 的 `max_tokens`；`temperature`、`top_p`、`text.format`（结构化输出）等忽略，
  响应对象里照原样回显。
- **响应**：输出到上限（含上下文用满）时状态为 `incomplete`，原因 `max_output_tokens`；拒答为 `incomplete`，原因
  `content_filter`。流式按官方的事件顺序发（`response.created` 到 `response.completed`），补 ping 同 Chat Completions。
- **用量**：`input_tokens` 是输入、缓存读取、缓存写入之和，`input_tokens_details.cached_tokens` 是缓存读取，`output_tokens`
  是输出（含思考；上游不单报思考，`reasoning_tokens` 为 0）。缓存同 Chat Completions，按顶层的自动断点模拟。
- **会话**：`prompt_cache_key` 当作会话标识（Codex 填会话 ID）。

## Gemini

请求先转成 Messages，再按上面的规则转给上游；回复转回 Gemini 的 `GenerateContentResponse`：

- **写法**：字段名 camelCase 和 snake_case 都认（同官方）；路径里的模型名带不带 `models/` 前缀都行。
- **消息**：`systemInstruction` 作为系统提示（只取文字）；`contents` 里 `user`（或不写角色）是用户消息，`model` 是助手消息，
  其它角色返回 400。
- **内容**：文字；`inlineData` 的图片照转，音频、视频、PDF 等换成一句说明文字；`fileData` 的 http(s) 图片地址同 Messages 的
  `url` 来源（默认换成一句说明文字，打开远程图片内联后下载），文件 API 上传的文件网关取不到，返回 400。
- **函数调用**：`functionDeclarations` 照转（`parameters` 的 Gemini Schema 换成 JSON Schema，`parametersJsonSchema` 照用）；
  内置工具（Google 搜索、代码执行、网址上下文等）去掉；`toolConfig` 同 Chat Completions 的 `tool_choice`，不生效。
  - 返回的 `functionCall` 带 `id`，`functionResponse` 带回同一个 `id` 就按它对上；不带 `id` 的（Gemini 2.x 的写法）按名字和顺序配，
    对不上调用的结果去掉。
  - `response` 只有 `output`（或 `result`、`error`）一个字符串时用它作结果文字，否则用整个 `response` 的 JSON；只有 `error` 时
    标为出错。`parts` 里的图片放进工具结果。
- **思考**：`thinkingConfig` 换成思考强度：`thinkingLevel` 照传（`minimal` 按 `low`）；`thinkingBudget` 同 Messages 的
  `budget_tokens`，`0` 关掉思考，`-1` 由模型决定（同 `adaptive`）。不写时同 Messages 没要思考。
  - `includeThoughts` 为真时思考摘要作为 `thought: true` 的 part 返回，否则只回签名。
  - 签名放在思考之后第一个 part 的 `thoughtSignature` 上。客户端把历史原样带回（官方 SDK 的多轮对话就是这样）时，
    上游照常回放这段思考；没有签名的思考 part 去掉。
- **其它参数**：`maxOutputTokens` 同 Messages 的 `max_tokens`；`candidateCount` 只支持 1；`temperature`、`topP`、`topK`、
  `stopSequences`、`responseSchema`（结构化输出）、`safetySettings` 等忽略；`cachedContent`（上下文缓存）返回 400，
  每轮带上完整对话。
- **响应**：`finishReason` 为 `STOP`（正常结束、函数调用）、`MAX_TOKENS`（输出到上限、上下文用满）或 `SAFETY`（拒答）。
  流式不管 `alt` 参数，总是 SSE：每块一个 part，函数调用的参数齐了才发，最后一块带 `finishReason` 和用量；
  补 ping 同 Chat Completions。
- **用量**：`promptTokenCount` 是输入、缓存读取、缓存写入之和，`cachedContentTokenCount` 是缓存读取（为 0 时不给），
  `candidatesTokenCount` 是输出（含思考；上游不单报思考，不给 `thoughtsTokenCount`）。缓存同 Chat Completions，
  按顶层的自动断点模拟。
- **会话**：Gemini 没有会话字段，多人共用一个 Key 时用 `X-Session-Id` 请求头区分对话（见"会话粘性"）。

## 联网搜索

Claude Code 的 WebSearch 工具单独发搜索请求（工具只有 `web_search`）。这类请求不调用模型，网关直接调 Kiro 的搜索接口：

- **识别**：`tools` 里只有联网搜索工具（`web_search_20250305`、`web_search_20260209` 等），`tool_choice` 没禁止它，最后一条
  用户消息有文字。搜索词是这条消息，去掉 Claude Code 的前缀 `Perform a web search for the query: `。和其它工具一起声明时
  照常调用模型，联网搜索工具去掉。
- **回复**：`server_tool_use`（搜索词）、`web_search_tool_result`（标题、网址、发布时间，摘要放在 `encrypted_content`）和一段
  列出结果的正文（标题、网址、发布时间、摘要），结束原因 `end_turn`。只搜一次，不管 `max_uses`；正文没有引用（`citations`）。
- **网站限制**：`allowed_domains`、`blocked_domains` 拼成 `site:`、`-site:` 加进搜索词，结果再按它们过滤一遍（含子域名）；
  `user_location` 不支持。
- **选号和失败处理**和生成请求一样（会话粘性、换号、冷却、停用），搜索本身不扣 credit。
- **用量**：输入是本地估算的请求，输出按正文估算，`usage.server_tool_use.web_search_requests` 为 1；不模拟提示缓存，
  不按 credit 对齐。费用按官方价另加搜索费，每次 $0.01（每千次 $10），是附加费用；用量页的费用前有地球图标，悬停时单列一行。
- 适合 Claude Code 这类把搜索交给单独请求的客户端。其它客户端只声明联网搜索工具时，拿到的是结果列表，不是模型写的回答。

## 用量和费用

- **输入 token**：Claude 模型上游不报 token 数，只报上下文占用百分比和本次消耗的 credit。输入按百分比 × 模型的上下文窗口
  折算，再扣掉本轮输出（占用里含输出）；输出按本地估算。上游报了 token 用量的模型（含真实的缓存读写数）直接用上游的数。
  限制：Kiro 只返回思考的摘要，有的模型（如 Opus 5.5）不要思考时也会思考、什么都不返回；没返回的思考在占用里，Kiro 按输出扣
  credit，这里却算进了输入，所以报出的输出偏少、输入偏多。实测 Claude Code 会话里这部分不到输入的 2%，作答轮次的真实输出可到
  报出的 2 倍。本地估算的输入误差比这大得多（代码可低估一半），没法从占用里分出来；用量详情另存本地估算的输入供对照，不参与计费。
- **扣除 Kiro 系统提示**（默认开，"设置 → 价格 → 用量口径"）：Kiro 在每个请求里自带系统提示，按百分比折算的输入含这部分；
  扣掉后和官方 API 的口径一致。每个模型第一次用到时，用号池里的账号自动发一条极短的请求测出它的大小，之后每天重测；测量请求
  记进用量（密钥显示为"系统提示测量"）。关掉后输入含这部分。
- **模拟提示缓存**（默认开，同一处）：Kiro 上游自己做缓存，但不报 Claude 模型的缓存读写数。网关按官方规则模拟：
  - 只认客户端的缓存断点（块上的 `cache_control`，或顶层 `cache_control` 自动放在最后一块），每个断点最多回看 20 个位置
    （连续的工具调用、连续的工具结果各算一个位置），前缀不够模型的最小长度时不缓存。客户端没写断点的请求不缓存，
    OpenAI 接口（Chat Completions、Responses）和 Gemini 接口的请求按顶层的自动断点算。
  - 按 API Key 共享，按模型分开；默认 5 分钟过期、命中续期，断点写 `ttl: "1h"` 时 1 小时。
  - 换模型、改工具定义全部失效；改 system 只保留工具部分；改 `tool_choice`、思考参数、图片有无只让消息部分失效。
  - 上游开始返回后才写入，失败的请求不写。
  - 算出的缓存读取、写入（`usage` 里的 `cache_read_input_tokens`、`cache_creation_input_tokens` 和 `cache_creation` 的
    5 分钟、1 小时分档）按比例对到上游给的总量上，三项相加等于总输入；流式的 `message_start` 是按估算拆的，以
    `message_delta` 为准。费用按官方的缓存读写价算。
  - 缓存表在关停和在线升级时存进数据目录（`prompt-cache.bin`），重启后接着用。
- **缓存读写按 credit 对齐**（默认关，同一处，要设 credit 单价和对齐倍率）：对齐倍率是下游实际按官方价收费的倍率，和只给
  管理员看成本的下游倍率分开。请求结束后按这次实际扣的 credit 调整缓存读取、写入和普通输入的分配（总输入、输出不变），让
  官方价费用 × 对齐倍率 = credit × 单价，下游按这个倍率计费时每条记录都和 credit 折算一致。开着时报给下游的缓存读写不再是
  官方口径。调不到的按极限报，用量页的费用前标出没对齐，悬停看差额和原因。没对齐的几乎都是 credit 比按对齐倍率算的费用多、
  全部报成写入也不够：输出多的请求（Kiro 按输出扣的 credit 折合官方输出价的约两成，Opus 5.5 实测，对齐倍率低于这个比例时
  补不上）、输入很少的请求（credit 主要花在 Kiro 自带的系统提示上）、新增内容远多于已缓存部分的请求。每条记录存下对齐时的
  倍率和单价，之后改设置不影响已有记录。上游没给 credit、没有模型价格的请求不调整。
- **费用**：按 Anthropic 官方价格页的价格估算（每天同步，含 5 分钟、1 小时的缓存写入价；官方已退役、页面上仍列着价格的型号
  也读，如 Kiro 还在提供的 Sonnet 4.5），其它厂商的模型在"设置 → 价格"里
  手动设价，只显示、不扣费。用量页和概览同时显示官方价费用、credit 和折合的美元（credit × 单价，默认 $0.02，Kiro 付费套餐里
  credit 的价格）；设了下游倍率时，费用的算式里另有下游计费（官方价费用 × 倍率）。联网搜索另加搜索费（见"联网搜索"）。

## 账号分组

在账号页给账号分组（一个账号最多属于一个分组），在 API Key 里选"可用分组"后，这个 Key 只用这些分组的账号：

- 选号、换号重试和会话粘性都只在这些分组的账号里进行。没选分组的 Key 用全部账号；未分组的账号只给没选分组的 Key 用。
- `/v1/models` 只列这些分组的账号支持的模型，请求只有别的分组才有的模型按模型不存在返回 404。
- 这些分组里没有可用账号时返回 503，和整个号池没号时一样，报错不提分组；"没有可用账号"告警写明是哪些分组。
- 还有 Key 选着的分组不能删除，先在 Key 里去掉它；删除分组后它的账号变成未分组。

账号的标签只用于账号页的筛选和批量操作，不影响调度。

## 失败换号与冷却

上游的错误按类型处理，可恢复的让这个账号的这个模型冷却、换下一个账号重试（默认最多试 3 次，"设置 → 账号调度"里设）：

- **限流**：上游给了恢复时间就冷却到那时；没给的瞬时限流从 60 秒起，同一账号连续触发时翻倍，最长 5 分钟。
- **模型容量不足**：和账号无关，冷却 10 秒后换号。
- **额度用完**：冷却到上游给的恢复时间，没给时到账号额度的重置时间（每月 1 日），都不知道时冷却 1 小时。
- **5xx**：这个账号的这个模型休息 30 秒，换号。
- **声明的客户端版本太旧**：取 Kiro 官方最新的版本号，换号重试。
- **Key 无效或失效**：账号自动停用、发告警，换号重试。Key 恢复后在管理端重新导入即可启用。
- **账号被上游停用**（suspended）：账号自动停用、发告警，不再换号：被停用的原因可能和请求本身有关，换号可能连累其他账号。
  已经停用的账号再次收到停用不重复告警，也不再让号池暂停。
- **检测封禁账号**：上游的停用是临时的（TEMPORARILY_SUSPENDED），在账号页点"检测封禁"，每个被停用的账号用 Haiku 发一条
  测试消息，记进用量；正常返回的自动启用，仍被停用的保持停用。429 等确认不了是否恢复的不启用，提示稍后再测。
- **其它 403**：不换号，返回 503（客户端收到 403 会以为要重新登录）。
- **请求本身的问题**（其它 4xx，以及工具调用配对出错这类 5xx）：不换号，按上游的状态码和说明返回；上游加在说明前面的
  内部前缀去掉，措辞和官方一致（如图片无法处理时是 `Could not process image`）。
- **请求没发到上游**（连不上上游或账号绑定的代理、TLS 握手失败或超时）：上游没收到请求，不扣 credit。同一请求里这个账号
  第一次这样失败时不暂停，1 秒后再选一次（可能还是它，号池只有一个账号时也会重试）；再失败时，代理的问题暂停这个账号
  1 分钟并换号，其余换号。连不上代理时不改成直连。
- **请求发出后连接断开**：上游可能已经开始生成、扣了 credit，不在这个账号上重发，换号重试。
- **流式中途出错**：已经开始输出，不再换号，账号按上面的规则冷却或停用，流里补一个错误事件；上游太久没有数据时断开
  （"设置 → 账号调度 → 空闲超时"，默认 300 秒），返回 504；上游连接中途断开时返回 502。
- **客户端中途断开**：网关随即取消上游请求。Kiro 只在回复结束时计量，中途取消的请求不报用量、也不扣 credit，用量里记为
  "客户端取消"（499），没有 token 和费用。

都失败、或没有能用的账号时：最后一次连不上上游或代理时返回 503；账号都在冷却时返回 429，`Retry-After` 是最早恢复的时间；
账号都在忙（并发满）时返回 429、`Retry-After: 1`；其余返回 503。返回给客户端的错误说明不提账号、号池和封禁，具体原因看用量详情和日志。

- **额度避让**：剩余 credit 低于避让阈值（默认 10%）的账号先不选，能选的都低于阈值时照常选。额度每 15 分钟在后台刷新一次。
- **封禁保护**（默认关，"设置 → 账号调度"里开）：有账号被上游停用时，开启后整个号池再暂停一段时间（默认 6 小时，可设
  1～72 小时）。暂停期间所有请求直接返回 503，`Retry-After` 是到暂停结束的秒数，用量里记为"号池暂停"；到时自动恢复，
  管理端概览、账号页可以提前恢复。
- 上游返回了错误的请求，用量详情里有**请求摘要**（大小、对话条数、文字字数、图片、工具、生成参数，不含文字内容）和
  **上游原始错误**（前 4 KB），排查上游为什么拒绝。
- 需要看原文时，在"设置 → 数据"里打开**保存失败请求的正文**（默认关）：上游返回了错误的请求把实际发给上游的请求存下，在用量
  详情里下载。会保存用户的对话内容；每分钟最多存 10 条，最多保留最近 200 条、共 500 MB，超过用量保留期的随用量记录一起删，
  可随时清空。成功的请求不存。

## 会话粘性

同一对话优先用上次的账号：上游的缓存很可能按账号算，换号就命中不了、多花 credit。在"设置 → 账号调度 → 选号"里选会话粘性的
方式和闲置多久后失效（默认 1 小时）：

- **严格**（默认）：对话绑定一个账号。绑定的账号并发满、或还在新号预热的请求间隔内时先等它（最多等"并发满时最多等待"
  的时长，默认 30 秒），等不到再临时借别的账号。其余同"优先"。
- **优先**：绑定的账号暂时接不了时直接临时借别的账号。"暂时"指 5 分钟内能恢复：并发满、新号预热的请求间隔、短冷却
  （5xx、容量不足、瞬时限流）、代理暂停。临时借号不改绑定，下个请求回到原账号。绑定的账号恢复不了（停用或删除、不支持这个模型、
  额度用完或冷却超过 5 分钟、额度低于避让阈值）时才改绑到这次成功的账号。
- **关闭**：每个请求按选号方式选账号。

对话还没有绑定账号、或绑定的账号这次接不了时，按选号方式选：轮询（默认）、智能（按负载、剩余额度、近期失败率和流式首字
延迟打分）或重置优先（先用额度最快重置的账号）。每个账号同时处理的请求数有上限，默认按套餐档次（免费 2、Pro 5、
Pro+ 及以上 10），可以在"设置 → 账号调度"里改，也可以按账号单独设。

对话按"API Key + 模型 + 会话标识"认，会话标识按下面的顺序取：

1. `X-Claude-Code-Session-Id` 请求头：Claude Code 每个请求都带。子代理还带 `X-Claude-Code-Agent-Id`，单独认对话，
   不会影响主会话用的账号。
2. `X-Session-Id` 请求头：通用写法。多人共用一个 Key，或前面还有一层网关时，按人或按会话设置这个头，
   首条消息相同的不同对话就不会被认成一个。
3. `prompt_cache_key`：OpenAI 接口（Chat Completions、Responses）请求体里的缓存路由字段，同一个值的请求认作一个对话；
   Codex 在这里填会话 ID。
4. 发给上游的会话 ID（见"请求的转换"）：Claude Code 在 `metadata.user_id` 里带的会话，没有时按系统提示和第一条用户消息派生。

用量详情的"会话"一行显示沿用绑定的账号、临时借号、换号并改绑还是新对话，以及按什么认的对话。绑定只在内存里，
重启后对话重新选号。

## 新号预热与请求节奏

默认关，在"设置 → 预热节奏"里开。开启后刚导入的账号不立刻承接全部流量，而是从低并发、较大请求间隔起步，随号龄和累计成功数
逐步放开到正常水平，让上游看到渐进的使用曲线而不是突然打满；同时隔开同一账号的连续请求（最小间隔从预热初期降到稳态）。

- **预热进度**按累计成功数和号龄各算一份、取较大者：任一达标即视为预热完成。用较大者是为了重启后丢失内存里的成功计数时，
  老账号靠号龄仍是满进度、不会被重新限流。成功数或号龄任一填 0 表示该维度不参与。
- **并发**从"初始并发"随进度抬到账号的正常上限；**请求间隔**从"初始间隔"随进度降到"稳态间隔"（稳态间隔为 0 表示预热完成后不再限制）。
- 预热进度（成功计数、请求间隔）只在内存里，重启清零；号龄按账号导入时间算，不受重启影响。
- 请求遇到账号都在间隔内时，等到最早的账号放行就选号（受"并发满时最多等待"限制）。
- 账号页的状态列给预热中的账号标"预热 N%"，点开看进度、压低后的并发上限和请求间隔；并发列和用量详情里的
  "在用/上限"显示的也是压低后的上限。预热完成或关闭预热后不再显示。
