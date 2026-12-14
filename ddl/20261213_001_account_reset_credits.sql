-- 账号可用的额度重置卡张数（上游发的、用一张就把额度重置），随额度一起刷新；NULL 表示还没查到或上游没有重置卡。
ALTER TABLE accounts ADD COLUMN reset_credits INTEGER;
