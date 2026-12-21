-- 迁移 config_strategy 到 config_strategy_threshold。
-- 旧仓储已经改为读写 threshold 表，legacy.<group>.<item> 用于兼容原有调用方。
START TRANSACTION;

CREATE TABLE IF NOT EXISTS config_strategy_migration_backup LIKE config_strategy;
INSERT IGNORE INTO config_strategy_migration_backup SELECT * FROM config_strategy;

ALTER TABLE config_strategy_threshold MODIFY config_key varchar(128) NOT NULL;

INSERT INTO config_strategy_threshold
    (config_key, config_value, config_text, value_type, description, status)
SELECT
    CONCAT('legacy.', group_name, '.', item_key),
    CASE WHEN item_value REGEXP '^-?[0-9]+(\\.[0-9]+)?$' THEN CAST(item_value AS DECIMAL(20,8)) ELSE 0 END,
    item_value,
    UPPER(value_type),
    NULLIF(description, ''),
    is_enabled
FROM config_strategy
ON DUPLICATE KEY UPDATE
    config_value = VALUES(config_value),
    config_text = VALUES(config_text),
    value_type = VALUES(value_type),
    description = VALUES(description),
    status = VALUES(status);

DELETE FROM config_strategy;
COMMIT;

-- strategy_entry 的策略开关。config_value 取 1 开启，0 关闭。
INSERT INTO config_strategy_threshold
    (config_key, config_value, config_text, value_type, description, status)
VALUES
    ('strategy.enable_binary_yes_no', 1, '1', 'DECIMAL', '5.2 二元全覆盖', 1),
    ('strategy.enable_one_x2_yes_triple', 1, '1', 'DECIMAL', '5.1 1X2 YES 全覆盖', 1),
    ('strategy.enable_one_x2_no_triple', 1, '1', 'DECIMAL', '5.1 1X2 NO 全覆盖', 1),
    ('strategy.enable_one_x2_vs_half_spread_2leg', 1, '1', 'DECIMAL', '5.3 1X2 与半球两腿路径', 1),
    ('strategy.enable_one_x2_vs_half_spread_3leg', 1, '1', 'DECIMAL', '5.3 1X2 与半球三腿 YES 路径', 1),
    ('strategy.enable_one_x2_no_vs_half_spread_3leg', 1, '1', 'DECIMAL', '5.3 1X2 与半球三腿 NO 路径', 1)
ON DUPLICATE KEY UPDATE
    description = VALUES(description);

-- 删除已移除的 maker_arb 调度任务，防止旧配置继续触发。
DELETE FROM bot_schedule_config WHERE task_name = 'maker_arb';
