-- 策略常驻 FB executor 后台：calibrate-favorites 与 market-locked 轮询间隔（秒）。
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `value_type`, `description`, `status`)
VALUES
  ('fb_calibrate_favorites_interval_sec', 45.00000000, 'DECIMAL', '后台 POST calibrate-favorites 周期秒数（≥5）', 1),
  ('fb_market_lock_poll_interval_sec', 2.00000000, 'DECIMAL', '后台对收藏场次轮询 market-locked 周期秒数（≥0.5）', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`),
  `status` = VALUES(`status`);