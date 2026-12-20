-- 删除已移除的策略下单前全局锁与最小间隔配置。
DELETE FROM `config_strategy_threshold`
WHERE `config_key` IN ('strategy_global_fire_lock_enabled', 'strategy_fire_min_interval_sec');
