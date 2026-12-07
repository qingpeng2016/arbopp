-- 全进程两次 Fire（含 FB 模拟）最小间隔（秒）；0=不限制，仅进程内存计时。
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `value_type`, `description`, `status`)
VALUES
  ('strategy_fire_min_interval_sec', 0.00000000, 'DECIMAL', '两次 Fire 最小间隔秒数（0=不限制）；未满足时 skip=fire_min_interval', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`),
  `status` = VALUES(`status`);