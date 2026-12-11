-- 模型的原样对象：上游模型目录里每个模型的原始 JSON（Codex 模型目录格式，官方 Codex CLI 来取模型目录时原样转出），
-- 按内容去重：hash 是 body 的 SHA-256（十六进制），多个账号目录里一样的对象只存一份。账号的 models_json 里每个模型用
-- native 记它的 hash。saved_at 是最近一次写入（或再次写入）的时间：没有账号引用、又超过一段时间没写入的记录在保存
-- 新目录时清掉。
CREATE TABLE IF NOT EXISTS model_natives (
    hash     TEXT    PRIMARY KEY,
    body     TEXT    NOT NULL,
    saved_at INTEGER NOT NULL
) STRICT;
