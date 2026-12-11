-- 账号按额度窗口的设置（JSON，窗口名 → 设置，见 store.QuotaSetting）：limit 是调度上限（已用百分比），窗口已用到它时
-- 这个窗口管的模型不再派新请求，到重置为止。没设时为空串。
ALTER TABLE accounts ADD COLUMN quota_settings TEXT NOT NULL DEFAULT '';
