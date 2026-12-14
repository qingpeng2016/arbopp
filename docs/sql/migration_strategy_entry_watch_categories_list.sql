-- strategy_entry 监控分类。空=全部 category / sub_category；逗号分隔则只监听列出的分类。
-- 重复执行不覆盖已经填好的 item_value。
INSERT INTO `config_strategy` (`group_name`, `item_key`, `item_value`, `value_type`, `description`, `sort_no`, `is_enabled`) VALUES
  ('strategy_entry', 'watch_categories', '', 'string', '策略监听分类，逗号分隔 category 或 sub_category。空=全部。例：Football 或 Football,Basketball', 6, 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`);
