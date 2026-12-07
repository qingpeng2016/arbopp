-- FB 单注最小本金（与 API smin / 浏览器 min_stake 同单位）；HTTP 赛事详情无价限时用于份额门禁。
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `value_type`, `description`, `status`)
VALUES
  ('fb_min_stake', 10.00000000, 'DECIMAL', 'FB 最小投注本金；净兑付下限≥fb_min_stake×欧赔，否则不下单', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`),
  `status` = VALUES(`status`);