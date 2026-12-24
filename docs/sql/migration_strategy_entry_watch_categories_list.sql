-- strategy_entry 监控分类统一由 config_strategy_threshold.strategy_watch_categories 管理。
-- 清理旧的 Football-only 虚拟配置，避免它继续覆盖 threshold 表里的 JSON 分类配置。
DELETE FROM `config_strategy_threshold`
 WHERE `config_key` = 'legacy.strategy_entry.watch_categories';
