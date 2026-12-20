-- 手动事件触发式回测：用确定性的事件 payload 验证真实策略分支。
CREATE TABLE IF NOT EXISTS `backtest_manual_event` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `event_type` varchar(64) NOT NULL COMMENT '事件类型，例如 FB_SUCCESS_POLY_FAILURE、LEG_REPAIR_PRICE',
  `payload` json NOT NULL COMMENT '事件输入及模拟交易所回报',
  `status` varchar(24) NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING|RUNNING|COMPLETED|FAILED',
  `result` json DEFAULT NULL COMMENT '执行分支、模拟调用和错误结果',
  `error_text` varchar(1024) NOT NULL DEFAULT '',
  `created_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_backtest_manual_event_status` (`status`, `id`),
  KEY `idx_backtest_manual_event_type` (`event_type`, `created_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='手动事件触发式回测';

INSERT INTO `bot_schedule_config`
  (`module`, `task_name`, `interval_seconds`, `exe_sort`, `concurrency`, `description`, `is_enabled`, `is_strategy_enabled`, `is_primary_machine_run`)
SELECT 'less_one', 'manual_event_replay', 5, 38, 1,
       '消费 backtest_manual_event(PENDING)，验证 FB→POLY、风控和补腿分支', 1, 1, 0
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM `bot_schedule_config`
  WHERE `module` = 'less_one' AND `task_name` = 'manual_event_replay'
);

-- 示例：FB 成功后因最新 POLY ask 超过 1.01 而不发 POLY。
-- INSERT INTO `backtest_manual_event` (`event_type`, `payload`)
-- VALUES ('FB_SUCCESS_POLY_ASK_LIMIT',
--   JSON_OBJECT('qty', 100, 'max_cost', 1.01, 'fb_price', 0.40, 'poly_ask', 0.62,
--               'fb_result', 'success', 'poly_result', 'success'));
-- 示例：FB 成功、POLY 下单失败。
-- INSERT INTO `backtest_manual_event` (`event_type`, `payload`)
-- VALUES ('FB_SUCCESS_POLY_FAILURE',
--   JSON_OBJECT('qty', 100, 'max_cost', 1.01, 'fb_price', 0.40, 'poly_ask', 0.60,
--               'fb_result', 'success', 'poly_result', 'failure',
--               'repair_threshold', 0.99));
-- 示例：直接验证某个风控分支，不发任何模拟订单。
-- INSERT INTO `backtest_manual_event` (`event_type`, `payload`)
-- VALUES ('RISK_BLOCK', JSON_OBJECT('risk_reason', 'cooldown'));
-- 示例：补腿挂单价 = 阈值 0.99 - 已成交腿价格 0.40 = 0.59。
-- INSERT INTO `backtest_manual_event` (`event_type`, `payload`)
-- VALUES ('LEG_REPAIR_PRICE',
--   JSON_OBJECT('threshold', 0.99, 'filled_price', 0.40, 'repair_platform', 'POLYMARKET'));
