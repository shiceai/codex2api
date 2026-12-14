-- 账号单独的自动使用额度重置卡设置：NULL 表示跟随全局（调度设置），1 是开，0 是关。
ALTER TABLE accounts ADD COLUMN auto_reset_credits INTEGER;
