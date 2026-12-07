-- 下单量改为净兑付份额（min_order_qty / max_order_qty），废弃 min_amount / max_amount。
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('min_order_qty', 5.00000000, 'DECIMAL', '最小下单份额（净兑付，两腿对齐）', 1),
  ('max_order_qty', 5.00000000, 'DECIMAL', '最大下单份额（卖一不足时取 min(卖一, max)；小于 min 则不下单）', 1)
ON DUPLICATE KEY UPDATE
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

DELETE FROM config_strategy_threshold WHERE config_key IN ('min_amount', 'max_amount');