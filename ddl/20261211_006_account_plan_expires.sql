-- 账号订阅的到期时间（Unix 毫秒）：付费套餐当前周期的结束，由上游适配给出（如令牌里的声明），不知道时为 0。
-- 账号页标出快到期、已过期的账号，"订阅快到期"通知按它提前提醒。
ALTER TABLE accounts ADD COLUMN plan_expires_at INTEGER NOT NULL DEFAULT 0;
