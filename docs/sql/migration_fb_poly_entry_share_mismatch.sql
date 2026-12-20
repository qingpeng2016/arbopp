INSERT INTO config_strategy_threshold
  (config_key, config_value, value_type, description, status)
VALUES
  ('fb_poly_entry_max_share_mismatch_pct', 0.03, 'DECIMAL', 'FB/POLY 入场最大计划份额差比例，差额除以较大腿份额，0.03 表示 3%，0 表示要求份额相同', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value), value_type = VALUES(value_type), description = VALUES(description), status = VALUES(status);
