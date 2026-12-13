-- 代理的时区（IANA 名，如 America/Los_Angeles）：timezone 是手动指定的，空表示跟随出口；egress_timezone 是测试时测出的
-- 出口时区，测不出时为空。开着"按出口改写时区"时，经这个代理的请求把客户端上报的时区换成它（见 relay.Policy）。
ALTER TABLE proxies ADD COLUMN timezone TEXT NOT NULL DEFAULT '';
ALTER TABLE proxies ADD COLUMN egress_timezone TEXT NOT NULL DEFAULT '';
