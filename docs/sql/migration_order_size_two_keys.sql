-- 下单份额/金额配置收口为 2 项：max_order_qty、fb_min_stake（Poly 最小 $1 为代码常量）。
DELETE FROM config_strategy_threshold
WHERE config_key IN (
  'min_order_qty',
  'fb_max_stake',
  'poly_min_buy_usdc',
  'poly_max_buy_usdc'
);

INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('max_order_qty', 200.00000000, 'DECIMAL', '最大下单净兑付份额（各腿相同）', 1),
  ('fb_min_stake', 10.00000000, 'DECIMAL', 'FB 最小投注本金', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value),
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

-- 重新启用 1X2 三路 NO
UPDATE config_strategy_threshold
SET status = 1, updated_at = NOW()
WHERE config_key = '1x2_no_triple_max_cost';