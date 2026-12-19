-- 两项风控独立启停，默认关闭。配置启用后由 strategy_entry 参数刷新加载。
-- 重复执行仅更新说明，保留已设定的配置值和状态。
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
 ('fb_poly_jump_enabled', 0, 'DECIMAL', 'FB/Poly 行情突变拦截：1 开启，0 关闭', 1),
 ('fb_poly_jump_short_window_ms', 2000, 'DECIMAL', '突变短窗口毫秒', 1),
 ('fb_poly_jump_short_delta', 0.05, 'DECIMAL', '短窗口绝对价差，0.05=5 美分', 1),
 ('fb_poly_jump_long_window_ms', 5000, 'DECIMAL', '突变长窗口毫秒', 1),
 ('fb_poly_jump_long_delta', 0.10, 'DECIMAL', '长窗口绝对价差，0.10=10 美分', 1),
 ('fb_poly_jump_cooldown_ms', 5000, 'DECIMAL', '最后一次突变后的默认冷却时间，毫秒', 1),
 ('fb_poly_jump_recheck_enabled', 1, 'DECIMAL', '冷却期向下突变且价格持续稳定时，允许完整双腿 REST 复核后开仓，1 开启，0 关闭', 1),
 ('fb_poly_jump_probe_enabled', 1, 'DECIMAL', '冷却期 FB 只读行情采样：1 开启，0 关闭，需同时开启突变与 REST 风控', 1),
 ('fb_poly_jump_probe_interval_ms', 1000, 'DECIMAL', '同一 FB 选项冷却期行情采样间隔毫秒（至少 500）', 1),
 ('fb_poly_prefire_rest_enabled', 0, 'DECIMAL', 'FB/Poly 开仓前双腿 REST 行情及收益复核：1 开启，0 关闭', 1),
 ('fb_poly_prefire_rest_timeout_ms', 500, 'DECIMAL', '双腿 REST 并发查询总超时毫秒', 1),
 ('fb_poly_prefire_rest_max_age_ms', 1500, 'DECIMAL', 'Poly REST 返回盘口最大允许年龄毫秒', 1)
ON DUPLICATE KEY UPDATE description=VALUES(description);
