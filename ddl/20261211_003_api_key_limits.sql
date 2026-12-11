-- API Key 的请求限制：max_concurrency 是同时执行的请求上限（HTTP 一个请求算一个，WebSocket 每个 response.create
-- 算一个），rpm 是每分钟放行的请求数上限；0 表示不限。
ALTER TABLE api_keys ADD COLUMN max_concurrency INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN rpm INTEGER NOT NULL DEFAULT 0;
