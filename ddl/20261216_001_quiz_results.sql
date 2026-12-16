-- 降智检测的答题记录（见 relay/quiz.go）：用指定账号答有标准答案的题，记答对答错和推理用了多少 Token。每个账号只留
-- 最近 50 条，账号删除时一并删除，时间都是 Unix 毫秒。
-- batch_id 是检测任务的 ID（开始时间，同一次检测的记录相同）；question 是题目 ID（内置题如 candy，自定义题是题库里的 ID），
-- question_name、expected 是答题时题目的名称和标准答案（题库改了也看得懂旧记录）；outcome 是 correct（答对）、wrong（答错）、
-- failed（没答成：上游出错、超时、回答不完整或没有正文）。reasoning_median 是同一次检测里同题、同模型、同推理强度的
-- 有效回答（答对或答错）推理 Token 的中位数，不到 3 条时为 0，检测结束时写入。request_id 是本服务的请求 ID，和用量记录对得上。
CREATE TABLE IF NOT EXISTS quiz_results (
    id               INTEGER PRIMARY KEY,
    account_id       INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    batch_id         INTEGER NOT NULL,
    created_at       INTEGER NOT NULL,
    question         TEXT    NOT NULL,
    question_name    TEXT    NOT NULL,
    expected         TEXT    NOT NULL,
    model            TEXT    NOT NULL,
    effort           TEXT    NOT NULL DEFAULT '',
    outcome          TEXT    NOT NULL,
    answer           TEXT    NOT NULL DEFAULT '',
    input_tokens     INTEGER NOT NULL DEFAULT 0,
    output_tokens    INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_median INTEGER NOT NULL DEFAULT 0,
    duration_ms      INTEGER NOT NULL DEFAULT 0,
    served_model     TEXT    NOT NULL DEFAULT '',
    request_id       TEXT    NOT NULL DEFAULT '',
    status           INTEGER NOT NULL DEFAULT 0,
    error_kind       TEXT    NOT NULL DEFAULT '',
    error            TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS idx_quiz_results_account ON quiz_results(account_id, id);
