-- 模拟盘：不发真实交易所单，走完整流程（含内网 HEDGE）后 orders 状态 FILLED
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `value_type`, `description`, `status`)
VALUES
  ('strategy_sim_orders_enabled', 0.00000000, 'DECIMAL', '模拟下单（≥0.5 启用）：不调用交易所 API，TCP HEDGE 仍走内网，落库 FILLED', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`),
  `status` = 1;