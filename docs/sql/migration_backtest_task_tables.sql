-- Create the complete historical replay schema on older installations.
CREATE TABLE IF NOT EXISTS `backtest_task` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `map_key` varchar(192) NOT NULL DEFAULT '',
  `strategy_code` varchar(32) NOT NULL DEFAULT 'strategy_entry',
  `status` varchar(24) NOT NULL DEFAULT 'pending',
  `progress` tinyint unsigned NOT NULL DEFAULT 0,
  `error_text` varchar(512) NOT NULL DEFAULT '',
  `created_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_backtest_task_status` (`status`, `strategy_code`),
  KEY `idx_backtest_task_map` (`map_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='历史盘口回放任务';

CREATE TABLE IF NOT EXISTS `backtest_arb_binary_opportunity` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `backtest_task_id` bigint unsigned NOT NULL,
  `opp_kind` varchar(32) NOT NULL,
  `map_key` varchar(192) DEFAULT NULL,
  `category` varchar(200) DEFAULT NULL,
  `sub_category` varchar(200) DEFAULT NULL,
  `competition` varchar(64) DEFAULT NULL,
  `competition_en` varchar(128) DEFAULT NULL,
  `leg_1_platform` varchar(32) DEFAULT NULL,
  `leg_1_info` mediumtext NOT NULL,
  `leg_1_order_books` mediumtext NOT NULL,
  `leg_2_platform` varchar(32) DEFAULT NULL,
  `leg_2_info` mediumtext NOT NULL,
  `leg_2_order_books` mediumtext NOT NULL,
  `leg_3_platform` varchar(32) DEFAULT NULL,
  `leg_3_info` mediumtext NOT NULL,
  `leg_3_order_books` mediumtext NOT NULL,
  `leg_1_best_ask` decimal(20,8) DEFAULT NULL,
  `leg_2_best_ask` decimal(20,8) DEFAULT NULL,
  `leg_3_best_ask` decimal(20,8) DEFAULT NULL,
  `total_cost` decimal(20,8) NOT NULL,
  `profit_space` decimal(20,8) NOT NULL,
  `arb_qty` decimal(20,8) NOT NULL DEFAULT 0,
  `arb_profit` decimal(20,8) NOT NULL DEFAULT 0,
  `arb_profit_amount` decimal(20,8) NOT NULL DEFAULT 0,
  `threshold_key` varchar(64) NOT NULL,
  `threshold_value` decimal(20,8) NOT NULL,
  `book_updated_at` datetime DEFAULT NULL,
  `snapshot_at` datetime NOT NULL,
  `snapshot_at_ms` bigint NOT NULL DEFAULT 0,
  `created_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_bt_opp_task` (`backtest_task_id`, `snapshot_at`),
  KEY `idx_bt_opp_map` (`map_key`, `snapshot_at`),
  KEY `idx_bt_opp_snap_ms` (`backtest_task_id`, `snapshot_at_ms`),
  UNIQUE KEY `uk_bt_opp_snap_legs` (`backtest_task_id`, `snapshot_at_ms`, `opp_kind`, `map_key`(96), `total_cost`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='回测套利机会';

INSERT INTO `bot_schedule_config`
  (`module`, `task_name`, `interval_seconds`, `exe_sort`, `concurrency`, `description`, `is_enabled`, `is_strategy_enabled`, `is_primary_machine_run`)
SELECT 'less_one', 'backtest_replay', 5, 37, 1,
       '消费 backtest_task(pending)，按历史盘口重放 strategy_entry', 1, 1, 0
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM `bot_schedule_config`
  WHERE `module`='less_one' AND `task_name`='backtest_replay'
);

UPDATE `bot_schedule_config`
SET `is_enabled`=1, `is_strategy_enabled`=1
WHERE `module`='less_one' AND `task_name`='backtest_replay';
