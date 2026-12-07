-- 全进程 Fire 串行：有场次正在 Fire（含 FB dry_run 模拟）时，其它场次不再触发下单。
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `value_type`, `description`, `status`)
VALUES
  ('strategy_global_fire_lock_enabled', 0.00000000, 'DECIMAL', '全进程 Fire 全局锁（≥0.5 启用）：一笔 Fire 进行中时其它 map_key 跳过，skip=global_fire_lock_held', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`),
  `status` = VALUES(`status`);