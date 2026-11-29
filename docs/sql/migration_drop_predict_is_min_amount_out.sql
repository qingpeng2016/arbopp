-- Predict 固定份额（isMinAmountOut=false）已写死在 strategy_entry；删除废弃配置键。
DELETE FROM config_strategy_threshold WHERE config_key = 'predict_is_min_amount_out';