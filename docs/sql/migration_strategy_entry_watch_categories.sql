-- 策略监控和下单分类。可重复执行，保留已设置的分类与启用状态。
SET @watch_categories_ddl = IF(
  EXISTS (
    SELECT 1
    FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'config_strategy_threshold'
      AND COLUMN_NAME = 'config_text'
  ),
  'SELECT 1',
  'ALTER TABLE `config_strategy_threshold` ADD COLUMN `config_text` TEXT NULL COMMENT ''文本配置值'' AFTER `config_value`'
);
PREPARE watch_categories_stmt FROM @watch_categories_ddl;
EXECUTE watch_categories_stmt;
DEALLOCATE PREPARE watch_categories_stmt;

INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `config_text`, `value_type`, `description`, `status`)
VALUES ('strategy_watch_categories', 0, NULL, 'JSON', '策略监控及下单分类 JSON；大类对应子类数组，空数组放行该大类全部子类', 1)
ON DUPLICATE KEY UPDATE `description` = VALUES(`description`);

-- 停用旧脚本版本后执行以下示例，可切为单条 JSON 配置并仅监控足球。
-- START TRANSACTION;
-- INSERT INTO `config_strategy_threshold` (`config_key`, `config_value`, `config_text`, `value_type`, `status`)
-- VALUES ('strategy_watch_categories', 0, '{"Sports":["Football"]}', 'JSON', 1)
-- ON DUPLICATE KEY UPDATE `config_text` = VALUES(`config_text`), `value_type` = VALUES(`value_type`), `status` = VALUES(`status`);
-- DELETE FROM `config_strategy_threshold` WHERE `config_key` = 'strategy_watch_sub_categories';
-- COMMIT;
