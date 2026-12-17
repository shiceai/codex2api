-- 代理流量：经代理的连接收发的字节数，按代理和小时累加（hour 是这一小时的起点，Unix 毫秒，UTC 整点），上行是发出的、
-- 下行是收到的。没有流量的小时不记，代理删除时一并删除。
CREATE TABLE IF NOT EXISTS proxy_traffic (
    proxy_id   INTEGER NOT NULL REFERENCES proxies(id) ON DELETE CASCADE,
    hour       INTEGER NOT NULL,
    up_bytes   INTEGER NOT NULL DEFAULT 0,
    down_bytes INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (proxy_id, hour)
) STRICT;

-- 代理的流量周期：traffic_cycle_day 是每月几号开始新的一期（1～31，那个月没有这一天时用月底）；traffic_reset_at 是
-- 手动重置的时间（0 为没有），之后的流量算新的一期，traffic_reset_up、traffic_reset_down 是重置那一小时里重置前已记的
-- 字节数（从这一小时里扣掉）。
ALTER TABLE proxies ADD COLUMN traffic_cycle_day INTEGER NOT NULL DEFAULT 1;
ALTER TABLE proxies ADD COLUMN traffic_reset_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE proxies ADD COLUMN traffic_reset_up INTEGER NOT NULL DEFAULT 0;
ALTER TABLE proxies ADD COLUMN traffic_reset_down INTEGER NOT NULL DEFAULT 0;
