-- Maker 挂单套利策略独立配置表（node=ALL）
-- 含与 strategy_entry 同口径的核心配置：
--   max_order_count / strategy_sim_orders_enabled / strategy_watch_categories
-- 以及 Maker 做市报价、改价防抖、盘口急撤、敞口与熔断风控配置。

CREATE TABLE IF NOT EXISTS `config_strategy_marker` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT,
  `config_key` varchar(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL,
  `config_value` decimal(20,8) NOT NULL,
  `config_text` text COLLATE utf8mb4_unicode_ci COMMENT '文本配置值',
  `value_type` varchar(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'DECIMAL',
  `description` varchar(500) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci DEFAULT NULL,
  `status` tinyint NOT NULL DEFAULT '1',
  `created_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_config_key` (`config_key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='Maker挂单套利策略独立配置表';

INSERT INTO `config_strategy_marker` (`config_key`, `config_value`, `config_text`, `value_type`, `description`, `status`) VALUES
  ('enabled',                      1.00000000, NULL,                                     'DECIMAL', 'Maker策略总开关：1=运行，0=撤光挂单待机', 1),
  ('max_order_count',             20.00000000, NULL,                                     'DECIMAL', '进程实盘成交对冲次数上限（达限后撤单停发实盘；<=0=不限制；热路径只读内存）', 1),
  ('strategy_sim_orders_enabled',  1.00000000, NULL,                                     'DECIMAL', '是否开启模拟盘（1=模拟盘不发实盘单落库is_sim=1；0=实盘）', 1),
  ('strategy_global_fire_lock_enabled', 0.00000000, NULL,                                 'DECIMAL', '全进程 Fire 全局锁（≥0.5 启用）：避免多场次抢 FB executor', 1),
  ('strategy_fire_min_interval_sec',    0.00000000, NULL,                                 'DECIMAL', '两次 Fire 最小间隔秒（0=不限制）', 1),
  ('strategy_watch_categories',    0.00000000, '{"sports":["basketball","football"]}',   'JSON',    '监控类目过滤JSON，与strategy_entry格式完全一致；空文本表示不过滤', 1),
  ('max_groups',                  20.00000000, NULL,                                     'DECIMAL', '最多同时监控并挂单的map_key场次数（按成交额倒序）', 1),
  ('pre_event_scan_minutes',     180.00000000, NULL,                                     'DECIMAL', '开赛前纳入扫描的分钟数（0=不限制开赛时间）', 1),
  ('end_event_scan_minutes',     180.00000000, NULL,                                     'DECIMAL', '比赛结束后保留扫描的宽限分钟数（0=不限制）', 1),
  ('allow_pre_event',              1.00000000, NULL,                                     'DECIMAL', '是否允许赛前盘挂单（1=允许，0=禁止）', 1),
  ('allow_live_event',             1.00000000, NULL,                                     'DECIMAL', '是否允许滚球盘挂单（1=允许，0=禁止）', 1),
  ('max_poly_delay_sec',           1.00000000, NULL,                                     'DECIMAL', '允许对冲腿Polymarket滚球最大延迟秒数（0=仅0秒盘如NBA；1=允许1秒盘；<0=不限）', 1),
  ('min_quote_shares',             5.00000000, NULL,                                     'DECIMAL', '单笔允许最小下单份额（份，仅实盘生效，模拟盘不限制；低于不挂单）', 1),
  ('max_quote_shares',            10.00000000, NULL,                                     'DECIMAL', '单笔允许最大下单份额（份，仅实盘生效，模拟盘不限制；每份赛后兑付$1）', 1),
  ('max_market_exposure_usdc',    15.00000000, NULL,                                     'DECIMAL', '单场map_key累计已成交最大敞口上限（USDC，仅实盘生效，模拟盘不限制）', 1),
  ('max_total_exposure_usdc',     25.00000000, NULL,                                     'DECIMAL', '进程全局所有场次最大敞口总额上限（USDC，仅实盘生效，模拟盘不限制）', 1),
  ('pre_target_margin',            0.02500000, NULL,                                     'DECIMAL', '赛前盘目标净毛利（0.025=2.5%）', 1),
  ('live_target_margin',           0.03000000, NULL,                                     'DECIMAL', '滚球盘目标净毛利（0.03=3%）', 1),
  ('slippage_buffer',              0.00500000, NULL,                                     'DECIMAL', '定价时为Poly对冲预留的滑点缓冲垫（绝对价差）', 1),
  ('hedge_max_slippage',           0.03000000, NULL,                                     'DECIMAL', 'Poly FAK对冲追价允许的最大绝对滑点（如0.03）', 1),
  ('min_poly_depth_mult',          3.00000000, NULL,                                     'DECIMAL', 'Poly对侧卖一深度须>=挂单份数的倍数（低于则撤单）', 1),
  ('min_poly_depth_usdc',         50.00000000, NULL,                                     'DECIMAL', 'Poly对侧卖一深度最低美元金额（低于则撤单）', 1),
  ('max_poly_spread',              0.04000000, NULL,                                     'DECIMAL', 'Poly买卖价差(ask-bid)急撤阈值，超过立刻撤光该场SX挂单', 1),
  ('poly_stale_ms',            30000.00000000, NULL,                                     'DECIMAL', 'Poly连接静默毫秒数（含PONG）。短于30000仍按30000。盘口没变化不撤，连接没消息才撤', 1),
  ('safe_reprice_cooldown_ms',  2500.00000000, NULL,                                     'DECIMAL', '安全方向（Poly降价）改价冷却毫秒数，防触发429限频', 1),
  ('min_reprice_tick',             0.00500000, NULL,                                     'DECIMAL', '最小改价变动步长，变动小于该值不发撤改请求', 1),
  ('sx_odds_step',                 0.00250000, NULL,                                     'DECIMAL', 'SX Bet挂单赔率最小步长（向下取整到合法ladder）', 1),
  ('sx_maker_fee_rate',            0.00000000, NULL,                                     'DECIMAL', 'SX Bet Maker赢家净利费率（0=免手续费；支持启动自动校准）', 1),
  ('poly_taker_fee_coef',          0.05000000, NULL,                                     'DECIMAL', 'Polymarket体育Taker费系数：fee=coef*p*(1-p)', 1),
  ('heartbeat_timeout_sec',       30.00000000, NULL,                                     'DECIMAL', 'SX Bet官方Heartbeat超时秒数（断线自动撤单）', 1),
  ('max_consecutive_hedge_fail',   2.00000000, NULL,                                     'DECIMAL', '连续对冲失败触发全局熔断撤单的次数阈值', 1),
  ('hedge_fail_cooldown_sec',    120.00000000, NULL,                                     'DECIMAL', '单场对冲失败或被毒流打穿后的冷却秒数', 1),
  ('reconcile_interval_sec',      20.00000000, NULL,                                     'DECIMAL', '热刷新配置/场次/账号的周期秒数', 1),
  ('live_max_poly_delay_sec',      1.00000000, NULL,                                     'DECIMAL', '滚球阶段允许的Poly最大下单延迟秒数（1=允许1秒盘；0=仅0秒盘；<0沿用max_poly_delay_sec）', 1),
  ('live_min_poly_price',          0.08000000, NULL,                                     'DECIMAL', '滚球最低允许价格（低于该价拒挂防极端低价爆赔）', 1),
  ('live_max_poly_price',          0.92000000, NULL,                                     'DECIMAL', '滚球最高允许价格（高于该价拒挂防垃圾时间剧变）', 1),
  ('live_jump_window_sec',         5.00000000, NULL,                                     'DECIMAL', '滚球剧烈跳价监测时间窗口（秒；<=0关闭）', 1),
  ('live_jump_threshold',          0.03000000, NULL,                                     'DECIMAL', '滚球窗口内Poly跳价或SX急跌触发0延迟急撤的价差阈值（0.03=3%）', 1),
  ('live_jump_cooldown_sec',      30.00000000, NULL,                                     'DECIMAL', '触发滚球跳价急撤后的单场冷静期（秒）', 1),
  ('live_end_guard_minutes',       5.00000000, NULL,                                     'DECIMAL', '距赛程EventEndTime结束前N分钟停止滚球挂单并急撤（分钟）', 1),
  ('enable_half_handicap',         1.00000000, NULL,                                     'DECIMAL', '是否启用.5半分让分互补套利（HANDICAP_HALF_YES_NO，1=开，0=关）', 1),
  ('enable_half_total',            1.00000000, NULL,                                     'DECIMAL', '是否启用.5半分大小球互补套利（TOTAL_HALF_YES_NO，1=开，0=关）', 1),
  ('enable_cross_market_arb',      1.00000000, NULL,                                     'DECIMAL', '是否启用1X2三路与1X2↔±0.5让分跨盘口合成套利（§5.1/§5.3，1=开，0=关）', 1),
  ('dynamic_sizing_config',        0.00000000, '{"enabled":false,"sim_sx_wallet_usdc":3000,"sim_poly_wallet_usdc":3000,"pre_max_quote_shares":60,"live_max_quote_shares":20,"pre_max_sx_stake_usdc":60,"live_max_sx_stake_usdc":20,"pre_max_poly_hedge_usdc":60,"live_max_poly_hedge_usdc":20,"cash_balance_safety_ratio":0.85,"max_resting_poly_leverage":1.0,"pre_depth_safety_mult":3.0,"live_depth_safety_mult":4.0,"urgent_depth_safety_mult":2.0,"poly_book_walk_levels":5,"poly_book_max_walk_price":0.015,"max_walk_price_sacrifice":0.01,"quote_size_buckets":[6,10,15,25,40,60,100]}', 'JSON', '01-动态份额与多档深度子策略统一JSON配置（省略字段沿用代码默认值；enabled控制启停）', 1)
ON DUPLICATE KEY UPDATE
  `description` = VALUES(`description`);

-- 注册到 bot_schedule_config 统一调度表（run_platform='["ALL"]'：仅在 node=ALL 节点运行，避免 POLY/PRED 单节点误启）
INSERT INTO `bot_schedule_config` (
  `module`, `task_name`, `interval_seconds`, `exe_sort`, `concurrency`,
  `description`, `is_enabled`, `is_strategy_enabled`, `is_primary_machine_run`, `run_platform`
) VALUES (
  'less_one', 'maker_arb', 5, 42, 1,
  'SX Bet Maker挂单 + Polymarket Taker对冲独立套利策略（读 config_strategy_marker）',
  1, 1, 0, '["ALL"]'
)
ON DUPLICATE KEY UPDATE
  `interval_seconds` = VALUES(`interval_seconds`),
  `exe_sort` = VALUES(`exe_sort`),
  `description` = VALUES(`description`),
  `run_platform` = VALUES(`run_platform`);
