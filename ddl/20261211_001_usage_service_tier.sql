-- 用量记录补三项，按它们计价：
-- service_tier 是请求的服务档位（Responses 的 service_tier，去掉首尾空白、转小写），没写时为空串；
-- cache_write_long_tokens 是写缓存（cache_write_tokens）里按长留存写入的部分（OpenAI 的 12 小时档），上游没报时为 NULL；
-- web_search_calls 是这次回复里网页搜索的次数。
ALTER TABLE usage_records ADD COLUMN service_tier TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_records ADD COLUMN cache_write_long_tokens INTEGER;
ALTER TABLE usage_records ADD COLUMN web_search_calls INTEGER NOT NULL DEFAULT 0;
