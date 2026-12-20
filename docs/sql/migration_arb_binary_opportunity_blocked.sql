-- 下单前拦截的独立审计表：与原始机会 ID 一一关联，完整保留发现时盘口与检查现场。
-- 应用在写入机会的同一事务中写审计表；普通候选淘汰不写入，实际下单前拦截均保留。
CREATE TABLE IF NOT EXISTS arb_binary_opportunity_blocked (
  opportunity_id BIGINT UNSIGNED NOT NULL COMMENT 'arb_binary_opportunity.id',
  opp_kind VARCHAR(32) NOT NULL,
  map_key VARCHAR(192) DEFAULT NULL,
  category VARCHAR(200) DEFAULT NULL,
  sub_category VARCHAR(200) DEFAULT NULL,
  competition VARCHAR(64) DEFAULT NULL,
  competition_en VARCHAR(128) DEFAULT NULL,
  skip_order_reason VARCHAR(128) NOT NULL COMMENT '拦截原因原始代码',
  skip_order_reason_desc VARCHAR(255) GENERATED ALWAYS AS (
    CASE skip_order_reason
      WHEN 'fb_sale_check_failed' THEN 'FB 开盘状态查询失败'
      WHEN 'fb_sale_closed' THEN 'FB 已封盘'
      WHEN 'fb_order_failed_poly_not_sent' THEN 'FB 下单未成功，未继续下 POLY'
      WHEN 'fb_poly_serial_price_limit' THEN 'FB 成交价与 POLY 最新卖一相加达到串行阈值，未下 POLY'
      WHEN 'fb_poly_jump_short_window' THEN 'Poly 卖一短周期价格突变，冷却中'
      WHEN 'fb_poly_jump_long_window' THEN 'Poly 卖一长周期价格突变，冷却中'
      WHEN 'fb_poly_jump_rest_difference' THEN 'Poly REST 卖一与发现机会时价格差异过大'
      WHEN 'fb_poly_jump_warming_up' THEN 'Poly 行情历史尚未积累完整窗口'
      WHEN 'fb_poly_jump_history_overflow' THEN 'Poly 突变检测窗口内历史记录不足'
      WHEN 'fb_poly_jump_book_unavailable' THEN 'Poly 盘口不可用或行情中断'
      WHEN 'fb_poly_jump_token_missing' THEN '缺少实际买入方向的 Poly token'
      WHEN 'fb_poly_jump_invalid_config' THEN '突变风控参数无效'
      WHEN 'fb_poly_jump_unavailable' THEN '突变风控不可用'
      WHEN 'fb_poly_rest_invalid_config' THEN 'REST 复核参数无效'
      WHEN 'fb_poly_rest_unavailable' THEN 'REST 复核接口或下单标的不可用'
      WHEN 'fb_poly_rest_quote_failed' THEN 'FB 或 Poly REST 行情查询失败或超时'
      WHEN 'fb_poly_rest_invalid_quote' THEN 'REST 行情或原下单参数无效'
      WHEN 'fb_poly_rest_stale_book' THEN 'Poly REST 盘口过期'
      WHEN 'fb_poly_rest_fb_odds_changed' THEN 'FB 实时赔率低于允许下单赔率'
      WHEN 'fb_poly_rest_fb_stake_limit' THEN 'FB 实时本金限额不足或不满足最小本金'
      WHEN 'fb_poly_rest_poly_tick_changed' THEN 'Poly 实时价格精度不符合限价'
      WHEN 'fb_poly_rest_poly_min_order' THEN 'Poly 不满足最小金额或份额'
      WHEN 'fb_poly_rest_poly_price_invalid' THEN 'Poly 含滑点及签名取整后的限价无效'
      WHEN 'fb_poly_rest_poly_depth' THEN 'Poly 当前限价范围内盘口深度不足'
      WHEN 'fb_poly_rest_amount_limit' THEN '重新计算后的订单金额超过上限'
      WHEN 'fb_poly_rest_qty_limit' THEN '计划下单份额超过当前上限'
      WHEN 'fb_poly_rest_invalid_fee' THEN '复核手续费参数或预期兑付无效'
      WHEN 'fb_poly_rest_cost_limit' THEN '按实时盘口及最差可接受赔率重算后成本超限'
      WHEN 'size_check_failed' THEN '下单份额、金额或盘口深度检查失败'
      WHEN 'predict_fee_shares_gt_book' THEN '手续费后所需份额超过当前盘口深度'
      WHEN 'non_terminal_orders' THEN '本场存在未终态订单，暂停继续开仓'
      WHEN 'map_key_lock_unavailable' THEN '本场下单锁被占用'
      WHEN 'max_order_count_reached' THEN '达到进程下单数量上限'
      ELSE CONCAT('其他下单前风控拦截：', skip_order_reason)
    END
  ) STORED COMMENT '风控拦截原因中文描述',
  node VARCHAR(32) DEFAULT NULL,
  selected_for_order TINYINT(1) DEFAULT NULL COMMENT '是否已选中准备发单；历史无法确定时 NULL',
  blocked_at_ms BIGINT UNSIGNED NOT NULL COMMENT '拦截时刻 UTC 毫秒；历史无拦截时间时使用发现时间',
  snapshot_at DATETIME NOT NULL COMMENT '发现机会时间 UTC',
  snapshot_at_ms BIGINT NOT NULL,
  leg_1_platform VARCHAR(32) DEFAULT NULL,
  leg_1_info MEDIUMTEXT NOT NULL,
  leg_1_best_ask DECIMAL(20,8) DEFAULT NULL,
  leg_1_order_books MEDIUMTEXT NOT NULL,
  leg_2_platform VARCHAR(32) DEFAULT NULL,
  leg_2_info MEDIUMTEXT NOT NULL,
  leg_2_best_ask DECIMAL(20,8) DEFAULT NULL,
  leg_2_order_books MEDIUMTEXT NOT NULL,
  leg_3_platform VARCHAR(32) DEFAULT NULL,
  leg_3_info MEDIUMTEXT NOT NULL,
  leg_3_best_ask DECIMAL(20,8) DEFAULT NULL,
  leg_3_order_books MEDIUMTEXT NOT NULL,
  total_cost DECIMAL(20,8) NOT NULL,
  profit_space DECIMAL(20,8) NOT NULL,
  arb_qty DECIMAL(20,8) NOT NULL COMMENT '盘口可套利份额，FB 无深度时可能为 0',
  arb_profit DECIMAL(20,8) NOT NULL,
  planned_qty DECIMAL(20,8) DEFAULT NULL COMMENT '计划对冲份额',
  planned_profit_usd DECIMAL(20,8) DEFAULT NULL COMMENT '计划份额乘以理论净利润；并非实际收益',
  threshold_key VARCHAR(64) NOT NULL,
  threshold_value DECIMAL(20,8) NOT NULL,
  ext_data JSON NOT NULL COMMENT '原始拦截现场、订单预检和风控参数/触发证据',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (opportunity_id),
  KEY idx_blocked_reason_time (skip_order_reason, blocked_at_ms),
  KEY idx_blocked_map_time (map_key, blocked_at_ms),
  KEY idx_blocked_time (blocked_at_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='strategy_entry 下单前拦截机会审计';

-- 幂等回填，已由应用写入的记录保留原现场。
INSERT INTO arb_binary_opportunity_blocked (
    opportunity_id, opp_kind, map_key, category, sub_category, competition, competition_en,
    skip_order_reason, node, selected_for_order, blocked_at_ms, snapshot_at, snapshot_at_ms,
    leg_1_platform, leg_1_info, leg_1_best_ask, leg_1_order_books, leg_2_platform, leg_2_info,
    leg_2_best_ask, leg_2_order_books, leg_3_platform, leg_3_info, leg_3_best_ask, leg_3_order_books,
    total_cost, profit_space, arb_qty, arb_profit, planned_qty, planned_profit_usd, threshold_key,
    threshold_value, ext_data
)
SELECT
    o.id, o.opp_kind, o.map_key, o.category, o.sub_category, o.competition, o.competition_en,
    JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')),
    LEFT(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.node')), 32),
    CASE JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order')) WHEN 'true' THEN 1 WHEN 'false' THEN 0 ELSE CASE WHEN LEFT(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')), 3) = 'fb_' THEN 1 END END,
    COALESCE(CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.blocked_at_ms')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.blocked_at_ms')) AS UNSIGNED) END, o.snapshot_at_ms),
    o.snapshot_at, o.snapshot_at_ms, o.leg_1_platform, o.leg_1_info, o.leg_1_best_ask,
    o.leg_1_order_books, o.leg_2_platform, o.leg_2_info, o.leg_2_best_ask, o.leg_2_order_books,
    o.leg_3_platform, o.leg_3_info, o.leg_3_best_ask, o.leg_3_order_books, o.total_cost, o.profit_space,
    o.arb_qty, o.arb_profit,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) AS DECIMAL(20,8)) END,
    (CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) AS DECIMAL(20,8)) END) * (CASE WHEN o.opp_kind='ONE_X2_NO_TRIPLE' THEN 2 ELSE 1 END - o.total_cost),
    o.threshold_key, o.threshold_value, IF(JSON_VALID(o.ext_data), o.ext_data, '{}')
FROM arb_binary_opportunity o
WHERE JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.ordered') = CAST('false' AS JSON)
      AND JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) = 'STRING'
      AND (
        JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order')) = 'true'
        OR (
          JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order') IS NULL
          AND JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) IN ('fb_sale_check_failed', 'fb_sale_closed', 'fb_order_failed_poly_not_sent', 'fb_poly_serial_price_limit', 'size_check_failed', 'predict_fee_shares_gt_book', 'non_terminal_orders', 'map_key_lock_unavailable', 'max_order_count_reached')
        )
      )
ON DUPLICATE KEY UPDATE opportunity_id=arb_binary_opportunity_blocked.opportunity_id;
