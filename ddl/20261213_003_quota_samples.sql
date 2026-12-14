-- 额度读数：账号级（不分模型）、窗口至少 7 天的额度窗口，已用比例变了（响应头或后台刷新）才记一条。额度预测拿它和
-- 用量记录配对，算每用掉 1% 额度对应多少 Token 和费用（见 relay/forecast.go）。period_ms 认窗口（一个账号同一长度
-- 只有一个账号级窗口），remaining 是剩余比例（0～1），时间都是 Unix 毫秒。只留最近 40 天，账号删除时一并删除。
CREATE TABLE IF NOT EXISTS quota_samples (
    account_id  INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    period_ms   INTEGER NOT NULL,
    observed_at INTEGER NOT NULL,
    remaining   REAL    NOT NULL,
    reset_at    INTEGER NOT NULL,
    PRIMARY KEY (account_id, period_ms, observed_at)
) STRICT;

-- 额度预测按账号和时间段汇总用量。
CREATE INDEX IF NOT EXISTS idx_usage_account_created ON usage_records(account_id, created_at);
