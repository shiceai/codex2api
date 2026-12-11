-- 账号模型目录的版本标记（上游给的，如目录响应的 ETag），随目录一起刷新，不知道时为空串。上游在生成响应里报的标记和
-- 它不同时，说明目录变了，后台刷新这个账号的目录。
ALTER TABLE accounts ADD COLUMN models_tag TEXT NOT NULL DEFAULT '';
