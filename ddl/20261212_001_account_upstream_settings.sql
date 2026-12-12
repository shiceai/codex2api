-- 账号的上游私有设置（JSON，由上游适配解释，比如客户端画像的选择）：通用层不认内容，只按字符串透传给适配，
-- 适配自己解析、合并（见 upstream.ClientProfiler）。空串表示跟随全局默认。令牌刷新、快照刷新都不动这一列。
ALTER TABLE accounts ADD COLUMN upstream_settings TEXT NOT NULL DEFAULT '';
