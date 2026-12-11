-- 价格改从 OpenAI 价格页同步：删掉 Anthropic 的官方价和上次的同步结果（启动后很快重新同步）；手动价换成按服务档位
-- 的写法，原来的价格作为标准档，长提示的分档改叫长上下文价，限时价和 1 小时写入价不再有。
DELETE FROM model_prices WHERE source = 'official' AND vendor = 'anthropic';
DELETE FROM settings WHERE key = 'price_sync';
UPDATE model_prices
SET price_json = json_object('standard', json(json_remove(
	json_set(price_json, '$.long', json(json_extract(price_json, '$.tier'))),
	'$.tier', '$.promo', '$.cache_write_1h', '$.long.cache_write_1h')))
WHERE source = 'manual' AND json_type(price_json, '$.standard') IS NULL;
