-- FB 成功后追加套利机会的订单追溯字段与内存脚本调度。
ALTER TABLE `orders`
  ADD COLUMN `append_arb_opp_no` varchar(64) NOT NULL DEFAULT '' COMMENT '由该订单触发的追加机会 arb_opp_no' AFTER `arb_opp_no`;

INSERT INTO `bot_schedule_config` (
  `module`, `task_name`, `interval_seconds`, `exe_sort`, `concurrency`,
  `description`, `is_enabled`, `is_strategy_enabled`, `is_primary_machine_run`
) VALUES (
  'less_one', 'append_arb_opp', 1, 41, 1,
  'FB 足额成交后的内存追加下单 worker', 1, 1, 0
) ON DUPLICATE KEY UPDATE
  `interval_seconds` = VALUES(`interval_seconds`),
  `description` = VALUES(`description`),
  `is_enabled` = 1,
  `is_strategy_enabled` = 1;
