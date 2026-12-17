-- 点数续用：credits_json 是账号的付费点数（上游报的状态，JSON，见 upstream.Credits），还没查到或上游没有点数时为空串；
-- use_credits 是账号的点数续用开关（套餐额度用完后扣点数接着用），默认关。
ALTER TABLE accounts ADD COLUMN credits_json TEXT NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN use_credits INTEGER NOT NULL DEFAULT 0;
-- 用量记录：这次是套餐额度用完、扣点数放行的（额度预测不算它）。
ALTER TABLE usage_records ADD COLUMN credits INTEGER NOT NULL DEFAULT 0;
