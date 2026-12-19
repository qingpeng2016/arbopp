-- 过渡版本：旧 strategy_entry 尚未发布事务双写时，每分钟补录源表尚未归档的拦截机会。
-- 需要 EVENT 权限和已启用的 event_scheduler。七天后自动停止，避免长期重复扫描。
-- 发布应用后可通过 DROP EVENT evt_arb_opp_blocked_reconcile 提前停止。
CREATE EVENT IF NOT EXISTS evt_arb_opp_blocked_reconcile
ON SCHEDULE EVERY 1 MINUTE
STARTS CURRENT_TIMESTAMP
ENDS CURRENT_TIMESTAMP + INTERVAL 7 DAY
ON COMPLETION PRESERVE
DO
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
LEFT JOIN arb_binary_opportunity_blocked existing ON existing.opportunity_id=o.id
WHERE existing.opportunity_id IS NULL
  AND JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.ordered') = CAST('false' AS JSON)
      AND JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) = 'STRING'
      AND (JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) IN ('fb_sale_check_failed', 'fb_sale_closed')
           OR LEFT(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')), 13) IN ('fb_poly_jump_', 'fb_poly_rest_'))
      AND COALESCE(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order')), 'null'), 'true') = 'true'
ON DUPLICATE KEY UPDATE opportunity_id=arb_binary_opportunity_blocked.opportunity_id;
