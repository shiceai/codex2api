-- 基线表结构（codex2api 第一版）。时间统一为 Unix 毫秒整数；JSON 以文本存储，在 Go 里解析。
-- 使用 STRICT 表让类型检查更接近 PostgreSQL，便于以后迁移。

-- 管理端可调的运行设置，键值存储。值统一存文本，含义和校验在 Go 里定义。
CREATE TABLE IF NOT EXISTS settings (
    key        TEXT    PRIMARY KEY,
    value      TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;

-- 代理：账号绑定一个代理后，额度、模型目录、生成请求都经它出网，连不上时不回落直连。
-- url_enc 是加密后的代理地址（含用户名密码）；接口只返回协议、host:port 和用户名，日志只写名称。
-- egress_*：最近一次成功检测到的出口（IP、国家两位代码、地区、城市、运营商 ASN，地区等来自 ipinfo.io，取不到时为空）；
-- 检测到出口和上次不同时，prev_egress_ip、egress_changed_at 记下原来的 IP 和时间。
-- check_error 是最近一次检测的失败原因，成功时为空；connect_ms 是和代理建立 TCP 连接的耗时，latency_ms 是经代理连上
-- 上游后在同一连接上再请求一次的往返（不含建连和握手），0 表示没测出来。
-- 停用（disabled）的代理不参与自动分配，绑定它的账号暂停调度（不改成直连）。
CREATE TABLE IF NOT EXISTS proxies (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    name              TEXT    NOT NULL DEFAULT '',
    url_enc           TEXT    NOT NULL,
    egress_ip         TEXT    NOT NULL DEFAULT '',
    egress_country    TEXT    NOT NULL DEFAULT '',
    prev_egress_ip    TEXT    NOT NULL DEFAULT '',
    egress_changed_at INTEGER NOT NULL DEFAULT 0,
    checked_at        INTEGER NOT NULL DEFAULT 0,
    check_error       TEXT    NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    egress_region     TEXT    NOT NULL DEFAULT '',
    egress_city       TEXT    NOT NULL DEFAULT '',
    egress_org        TEXT    NOT NULL DEFAULT '',
    latency_ms        INTEGER NOT NULL DEFAULT 0,
    connect_ms        INTEGER NOT NULL DEFAULT 0,
    status            TEXT    NOT NULL DEFAULT 'enabled'   -- enabled | disabled
) STRICT;

-- 账号分组：API Key 可以限定只用某些分组的账号，没限定的 Key 用全部账号。
-- 一个账号最多属于一个分组（accounts.group_id，NULL 是未分组），删分组时它的账号变成未分组。
CREATE TABLE IF NOT EXISTS account_groups (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_groups_name ON account_groups (name COLLATE NOCASE);

-- 账号：号池里的一个上游账号。通用列之外，上游私有的数据放在 JSON 列里，表结构不随上游变。
-- identity 是账号在上游的身份（由上游适配给出），同一个账号重复导入时相同，用来防重复导入；
-- credential_enc 是加密后的凭据（格式由上游适配定，如令牌 JSON），credential_hint 是界面和日志里的称呼（打过码）。
-- email、plan（套餐显示名）、tier（套餐档次 free、pro、ultra，决定默认并发上限）来自上游，不知道时为空。
-- models_json 是模型目录（id、name、上下文窗口），models_refreshed_at 是上次刷新的时间；
-- quota_json 是额度窗口（名称、适用的模型、剩余比例、重置时间、窗口长度），quota_refreshed_at 是上次刷新的时间，
-- 还没查过时为空串。synced_at 是上次导入或手动同步的时间。max_concurrency 是单独设置的并发上限，0 表示跟随全局默认值。
-- proxy_id 是绑定的代理，NULL 表示直连（或进程的 HTTPS_PROXY 环境变量）；还有账号绑定的代理不能删除。
CREATE TABLE IF NOT EXISTS accounts (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    identity            TEXT    NOT NULL,
    credential_enc      TEXT    NOT NULL,
    credential_hint     TEXT    NOT NULL DEFAULT '',
    email               TEXT    NOT NULL DEFAULT '',
    name                TEXT    NOT NULL DEFAULT '',
    plan                TEXT    NOT NULL DEFAULT '',
    tier                TEXT    NOT NULL DEFAULT '',
    status              TEXT    NOT NULL DEFAULT 'enabled',   -- enabled | disabled
    disabled_reason     TEXT    NOT NULL DEFAULT '',
    max_concurrency     INTEGER NOT NULL DEFAULT 0,
    models_json         TEXT    NOT NULL DEFAULT '[]',
    models_refreshed_at INTEGER NOT NULL DEFAULT 0,
    quota_json          TEXT    NOT NULL DEFAULT '',
    quota_refreshed_at  INTEGER NOT NULL DEFAULT 0,
    synced_at           INTEGER NOT NULL DEFAULT 0,
    proxy_id            INTEGER REFERENCES proxies(id),
    group_id            INTEGER REFERENCES account_groups(id) ON DELETE SET NULL,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_identity ON accounts(identity);

-- 账号标签：只用来在账号页筛选、批量勾选和备注，不影响调度。一个账号可以有多个标签，同一账号的标签不分大小写
-- 不重复（tag 的 COLLATE NOCASE 让主键按不分大小写比较），按添加先后排（rowid），删账号时连带删。
CREATE TABLE IF NOT EXISTS account_tags (
    account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    tag        TEXT    NOT NULL COLLATE NOCASE,
    PRIMARY KEY (account_id, tag)
) STRICT;

-- 账号 × 模型的冷却：上游限流、额度耗尽等情况下，该账号暂时不接这个模型的请求。
-- 落库是为了重启后不丢（额度耗尽可能要等到下个计费周期）。号池启动和重新加载时读入内存，选号只看内存。
-- until_at 过期的记录读取时顺手清掉。账号删除时一并删除。
CREATE TABLE IF NOT EXISTS account_cooldowns (
    account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    model      TEXT    NOT NULL,          -- 解析后实际发给上游的模型 ID
    until_at   INTEGER NOT NULL,          -- 冷却截止，Unix 毫秒
    reason     TEXT    NOT NULL DEFAULT '', -- 分类，如 rate_limit、quota_exhausted
    created_at INTEGER NOT NULL,
    PRIMARY KEY (account_id, model)
) STRICT;

-- 下游 API Key。expires_at 是到期时间，0 表示永不过期，到期后入站鉴权返回 401。
-- token_limit、token_period：Token 上限和周期（day 每天、month 每月、total 总量，按服务器时区划分），按用量记录的
-- total_tokens（输入 + 输出）累计；token_limit 为 0 表示不限，此时周期无意义。
-- allowed_models：允许请求的模型名（JSON 字符串数组，支持 * 通配），空表示不限制。
-- archived_tokens：用量记录清理前，把要删的记录的 Token 按 Key 累加到这里。"总量"上限按 已归档 + 现存记录 计，
-- 删旧记录不会让已用量变少；"每天""每月"上限只看保留期内的记录（保留期至少 32 天）。
CREATE TABLE IF NOT EXISTS api_keys (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT    NOT NULL DEFAULT '',
    key_hash        TEXT    NOT NULL,
    prefix          TEXT    NOT NULL DEFAULT '',
    status          TEXT    NOT NULL DEFAULT 'enabled',   -- enabled | disabled
    created_at      INTEGER NOT NULL,
    last_used_at    INTEGER NOT NULL DEFAULT 0,
    expires_at      INTEGER NOT NULL DEFAULT 0,
    token_limit     INTEGER NOT NULL DEFAULT 0,
    token_period    TEXT    NOT NULL DEFAULT '',
    allowed_models  TEXT    NOT NULL DEFAULT '',
    archived_tokens INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_hash ON api_keys(key_hash);

-- API Key 限定的分组，删 Key 时连带删；group_id 的外键不带 ON DELETE：还有 Key 限定着的分组不能删（管理接口先检查并
-- 说明是哪些 Key），否则只限定了这个分组的 Key 会悄悄变成能用全部账号。
CREATE TABLE IF NOT EXISTS api_key_groups (
    api_key_id INTEGER NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    group_id   INTEGER NOT NULL REFERENCES account_groups(id),
    PRIMARY KEY (api_key_id, group_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_api_key_groups_group ON api_key_groups (group_id);

-- 用量记录，每个下游请求一条。request_id 与响应头 X-Request-Id、日志里的 request_id 对应。protocol 是入站接口
-- （openai_responses 等）。prompt_tokens 是全部输入（含缓存读写），cached_tokens 是其中读缓存的部分，
-- cache_write_tokens 是其中写缓存的部分，thoughts_tokens 是输出里思考的部分；cached_tokens、cache_write_tokens、
-- thoughts_tokens、first_token_ms 允许 NULL：上游没给这项数据时界面显示"—"而不是 0；首字延迟只有流式请求有。
-- reasoning 是推理强度，resolved_model 是实际发给上游的模型。
-- client_ip、user_agent（截断到 512 字符）是客户端信息；detail_json 是耗时明细、选中时账号的并发占用、每次尝试的结果、
-- 失败原因（JSON），只在管理端的详情里用，不参与筛选。
-- cost_nanos 是按记录时的模型价格估算的费用，单位十亿分之一美元（整数，避免小数累加误差）；NULL 表示没有算：
-- 没有 token（失败的请求），或当时这个模型还没有价格。之后有了价格时补算 NULL 的记录，已算过的不随改价变化。
CREATE TABLE IF NOT EXISTS usage_records (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    api_key_id         INTEGER NOT NULL DEFAULT 0,
    account_id         INTEGER NOT NULL DEFAULT 0,
    request_model      TEXT    NOT NULL DEFAULT '',
    upstream_model     TEXT    NOT NULL DEFAULT '',
    prompt_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    total_tokens       INTEGER NOT NULL DEFAULT 0,
    status_code        INTEGER NOT NULL DEFAULT 0,
    stream             INTEGER NOT NULL DEFAULT 0,
    latency_ms         INTEGER NOT NULL DEFAULT 0,
    created_at         INTEGER NOT NULL,
    request_id         TEXT    NOT NULL DEFAULT '',
    cached_tokens      INTEGER,
    cache_write_tokens INTEGER,
    thoughts_tokens    INTEGER,
    first_token_ms     INTEGER,
    reasoning          TEXT    NOT NULL DEFAULT '',
    resolved_model     TEXT    NOT NULL DEFAULT '',
    client_ip          TEXT    NOT NULL DEFAULT '',
    user_agent         TEXT    NOT NULL DEFAULT '',
    detail_json        TEXT    NOT NULL DEFAULT '',
    cost_nanos         INTEGER,
    protocol           TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS idx_usage_created ON usage_records(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_account ON usage_records(account_id);
CREATE INDEX IF NOT EXISTS idx_usage_key     ON usage_records(api_key_id);
-- 补算费用时只扫有 token、还没算费用的记录。
CREATE INDEX IF NOT EXISTS idx_usage_unpriced ON usage_records(id) WHERE cost_nanos IS NULL AND total_tokens > 0;

-- 已清理的用量记录的合计：清理超过保留期的记录时，在同一个事务里先把要删的这批累加进来再删（见
-- store.PurgeUsageBatch），概览的"总"统计 = 这里 + 还在的记录，不受保留天数影响。只有一行（id = 1），
-- 没清理过时没有这一行。successes 是 2xx 的条数；unpriced 是有 Token 却没算出费用的条数；
-- first_at 是归档进来的记录里最早一条的时间（Unix 毫秒）。
CREATE TABLE IF NOT EXISTS usage_archive (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    requests      INTEGER NOT NULL DEFAULT 0,
    successes     INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cached_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens  INTEGER NOT NULL DEFAULT 0,
    cost_nanos    INTEGER NOT NULL DEFAULT 0,
    unpriced      INTEGER NOT NULL DEFAULT 0,
    first_at      INTEGER NOT NULL DEFAULT 0
) STRICT;

-- 失败请求的完整请求体：开了"保存失败请求的正文"（设置 → 数据，默认关）时，上游返回了错误的请求把实际发给上游的
-- JSON 用 gzip 压缩后存这里，管理端在用量详情里下载，排查上游为什么拒绝。含用户的对话内容。
-- request_id 对应 usage_records.request_id；size 是压缩前的字节数，body_gz 的长度是占用。
-- 只留最近的一部分（条数和总大小都有上限，见 relay 的 capture），超过用量保留期的随用量记录一起删。
CREATE TABLE IF NOT EXISTS request_bodies (
    request_id TEXT    PRIMARY KEY,
    body_gz    BLOB    NOT NULL,
    size       INTEGER NOT NULL,
    created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_request_bodies_created ON request_bodies (created_at);

-- 模型价格，用来按官方 API 价格估算用量的费用（只显示，不扣费）。
-- source 为 official 的从厂商官方价格页同步，每次同步按型号覆盖；source 为 manual 的是管理端手动设置的，
-- 同一个 model 上手动价优先，删除手动价即恢复官方价。
-- price_json 是单价（美元每百万 token，按百万分之一美元存整数）、按提示长度的分档和限时价，结构在 Go 里定义。
CREATE TABLE IF NOT EXISTS model_prices (
    model      TEXT    NOT NULL,            -- 官方价为官方型号 ID；手动价为号池里的模型名
    source     TEXT    NOT NULL,            -- official / manual
    vendor     TEXT    NOT NULL DEFAULT '', -- 官方价的来源厂商；手动价为空
    name       TEXT    NOT NULL DEFAULT '', -- 官方价格页上的显示名
    price_json TEXT    NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (model, source)
) STRICT;

-- 告警通知的渠道（"设置 → 通知"）：账号被封、Key 失效、没号可用等事件发到这些渠道。
-- type 是渠道类型（webhook、dingtalk、feishu、wecom、telegram）；config_enc 是加密后的配置 JSON（Webhook 地址、
-- 加签密钥、Bot Token、Chat ID 等，含凭据，不能明文落库）；enabled 为 0 时不发。
-- last_sent_at、last_error 是最近一次发送（含测试）的时间和失败原因，成功时 last_error 为空。
CREATE TABLE IF NOT EXISTS notify_channels (
    id           INTEGER PRIMARY KEY,
    name         TEXT    NOT NULL,
    type         TEXT    NOT NULL,
    enabled      INTEGER NOT NULL DEFAULT 1,
    config_enc   TEXT    NOT NULL,
    last_sent_at INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
) STRICT;
