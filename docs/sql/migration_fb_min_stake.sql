-- 份额只走 min_order_qty / max_order_qty；不再使用 config fb_min_stake。
DELETE FROM `config_strategy_threshold` WHERE `config_key` = 'fb_min_stake';
