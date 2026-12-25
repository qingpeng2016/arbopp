-- strategy_entry 的扫描与连接配置统一存放在 config_strategy_threshold。
-- 已存在的 threshold 行保留当前值。旧 config_strategy 有值时只回填缺失的行。

INSERT INTO `config_strategy_threshold`
    (`config_key`, `config_value`, `config_text`, `value_type`, `description`, `status`)
VALUES
    ('legacy.strategy_entry.max_groups', 50, '50', 'INT',
     'strategy_entry 同时监控的 map_key 组数上限；按成交额降序取前 N 组', 1),
    ('legacy.strategy_entry.pre_event_scan_minutes', 30, '30', 'INT',
     '最早 event_start_time <= now+N(UTC)；0 表示不按开赛时间过滤', 1),
    ('legacy.strategy_entry.end_event_scan_minutes', 180, '180', 'INT',
     'event_end_time + N(UTC) > now；0 表示不按结束时间过滤', 1),
    ('legacy.strategy_entry.ws_connect_stagger_ms', 0, '{"min_ms":0,"max_ms":2000}', 'JSON',
     '每场首次 WebSocket 建连前随机等待区间（毫秒）', 1),
    ('legacy.strategy_entry.watch_map_keys', 0, '', 'JSON',
     '可选的 strategy_entry map_key 白名单，空表示不限制', 1)
ON DUPLICATE KEY UPDATE
    `updated_at` = `updated_at`;

-- 旧表有值时，只填充 threshold 中尚未配置的对应键。
INSERT INTO `config_strategy_threshold`
    (`config_key`, `config_value`, `config_text`, `value_type`, `description`, `status`)
SELECT
    CONCAT('legacy.strategy_entry.', cs.`item_key`),
    CASE
        WHEN LOWER(cs.`value_type`) IN ('int', 'integer', 'decimal', 'number')
            THEN CAST(cs.`item_value` AS DECIMAL(20,8))
        ELSE 0
    END,
    cs.`item_value`,
    UPPER(cs.`value_type`),
    cs.`description`,
    cs.`is_enabled`
FROM `config_strategy` cs
LEFT JOIN `config_strategy_threshold` ct
    ON ct.`config_key` = CONCAT('legacy.strategy_entry.', cs.`item_key`)
WHERE cs.`group_name` = 'strategy_entry'
  AND cs.`item_key` IN ('max_groups', 'pre_event_scan_minutes', 'end_event_scan_minutes',
                        'ws_connect_stagger_ms', 'watch_map_keys')
  AND ct.`id` IS NULL;
