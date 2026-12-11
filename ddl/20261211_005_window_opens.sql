-- 重置后开窗的进度：按账号 × 额度窗口记一行，后台开窗任务读写（见 relay/windowopen.go）。落库是为了重启后不重发
-- 结果不明的开窗请求、不丢已登记的重置时间。时间都是 Unix 毫秒，0 表示没有。账号删除时一并删除。
CREATE TABLE IF NOT EXISTS window_opens (
    account_id    INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    window_name   TEXT    NOT NULL,           -- 额度窗口名（同 quota_settings 的键）
    reset_at      INTEGER NOT NULL DEFAULT 0, -- 登记的本轮重置时间：过了它 5 分钟还没人用就开窗
    completed_at  INTEGER NOT NULL DEFAULT 0, -- 已处理完（开过窗或有人用过）的那一轮的重置时间
    opened_at     INTEGER NOT NULL DEFAULT 0, -- 上次开窗成功的时间
    retry_at      INTEGER NOT NULL DEFAULT 0, -- 到期但没能开窗时，下次再看的时间
    observed_used INTEGER NOT NULL DEFAULT 0, -- 本轮看到过用量（1）：用来认出上游提前重置
    PRIMARY KEY (account_id, window_name)
) STRICT;
