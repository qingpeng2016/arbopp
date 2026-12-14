-- 仅初始化。先设定三项上限，最后将 enabled 设为 1。重跑不覆盖已有值。
-- 只作用于新发生的本机实盘双腿；补救单号 repair-<原 Poly orders.id>。
-- 亏损限制为目标数量全部成交的估算，部分成交或撤单仍有风险。
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
 ('fb_poly_repair_enabled', 0, 'DECIMAL', 'FB/Poly 单边自动补救：1 开启，0 关闭', 1),
 ('fb_poly_repair_max_loss_usd', 0, 'DECIMAL', '单次全额补救估算亏损上限 USD，含费用预留', 1),
 ('fb_poly_repair_max_slip', 0, 'DECIMAL', '单次补救最大绝对价差，0.03 表示每份 3 美分', 1),
 ('fb_poly_repair_max_notional_usd', 0, 'DECIMAL', '补救委托限价乘份额上限 USD，另受 max_order_amount 限制', 1)
ON DUPLICATE KEY UPDATE description=VALUES(description);
