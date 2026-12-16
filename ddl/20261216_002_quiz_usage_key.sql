-- 降智检测的用量记录改记到它自己的保留 Key ID（-1，见 relay.QuizKeyID）：之前和账号检测一样记在 0 下，用量列表显示成
-- "账号检测"、概览的统计也算进去。按答题记录里的请求 ID 认出来（答题记录每个账号只留最近 50 条，更早的认不出，照旧）。
UPDATE usage_records SET api_key_id = -1
WHERE api_key_id = 0
  AND request_id IN (SELECT request_id FROM quiz_results WHERE request_id <> '');
