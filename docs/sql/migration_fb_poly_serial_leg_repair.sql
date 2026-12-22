-- FB→POLY 串行风控与独立补腿任务配置。
INSERT INTO config_strategy_threshold
  (config_key, config_value, value_type, description, status)
VALUES
  ('fb_poly_serial_max_cost', 1.01, 'DECIMAL', 'FB 成交价 + POLY 最新 ask 必须严格小于该值', 1),
  ('fb_poly_leg_repair_threshold', 0.99, 'DECIMAL', '补腿后总成本与最低兑付之比的上限', 1)
ON DUPLICATE KEY UPDATE
  description = VALUES(description), status = VALUES(status);

INSERT INTO bot_schedule_config
  (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
VALUES
  ('less_one', 'fb_poly_leg_repair', 15, 80, 1, '扫描 FB/POLY 单腿订单，挂单补腿并同步补腿订单终态', 1, 1, 1)
ON DUPLICATE KEY UPDATE
  interval_seconds = VALUES(interval_seconds), description = VALUES(description), is_enabled = VALUES(is_enabled), is_strategy_enabled = VALUES(is_strategy_enabled), is_primary_machine_run = VALUES(is_primary_machine_run);

-- Keep operator overrides when installing the multi-leg repair worker.
INSERT IGNORE INTO config_strategy_threshold (config_key, config_value, value_type, description, status) VALUES
  ('fb_poly_repair_enabled', 1, 'INT', '自动挂单补齐已确认的两腿、三腿订单缺口', 1),
  ('fb_poly_repair_max_loss_usd', 0.50, 'DECIMAL', '补齐后最坏赛果允许的最大亏损（美元）', 1),
  ('fb_poly_repair_max_notional_usd', 10, 'DECIMAL', '单组补腿挂单总金额上限（美元）', 1),
  ('fb_poly_repair_max_slip', 0.05, 'DECIMAL', '补腿相对原始单价允许的最大上浮', 1);
