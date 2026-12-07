-- 模拟盘 A/B：放宽滚球 1s 延迟准入 + 略降滚球目标毛利，提高在挂覆盖与贴近 SX 卖一的概率（仅热更新，部署后 maker_arb reconcile 周期内生效）。
UPDATE `config_strategy_marker`
SET `config_value` = 0.03000000,
    `updated_at` = NOW()
WHERE `config_key` = 'live_target_margin' AND `status` = 1;

UPDATE `config_strategy_marker`
SET `config_value` = 1.00000000,
    `updated_at` = NOW()
WHERE `config_key` = 'live_max_poly_delay_sec' AND `status` = 1;