-- 设置为 WS 时沿用原有行情，HTTP 时由 REST 盘口触发策略；FB 始终使用 HTTP。
INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `config_text`, `value_type`, `description`, `status`)
VALUES ('strategy_market_feed_mode', 0, 'WS', 'TEXT', '策略行情模式：WS 或 HTTP；FB 两种模式均用 HTTP', 1)
ON DUPLICATE KEY UPDATE `description` = VALUES(`description`);

-- 切换到 HTTP
-- UPDATE `config_strategy_threshold` SET `config_text` = 'HTTP', `status` = 1 WHERE `config_key` = 'strategy_market_feed_mode';

-- 切回 WS
-- UPDATE `config_strategy_threshold` SET `config_text` = 'WS', `status` = 1 WHERE `config_key` = 'strategy_market_feed_mode';
