-- 迁移后自检（在目标库执行，看是否还缺 arb_opp_no）
SELECT 'arb_binary_opportunity' AS tbl,
       SUM(COLUMN_NAME = 'arb_opp_no') AS has_arb_opp_no_col,
       (SELECT COUNT(*) FROM information_schema.STATISTICS s
        WHERE s.TABLE_SCHEMA = DATABASE() AND s.TABLE_NAME = 'arb_binary_opportunity' AND s.INDEX_NAME = 'idx_arb_opp_no') AS has_idx_arb_opp_no
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'arb_binary_opportunity'
UNION ALL
SELECT 'orders',
       SUM(COLUMN_NAME = 'arb_opp_no'),
       (SELECT COUNT(*) FROM information_schema.STATISTICS s
        WHERE s.TABLE_SCHEMA = DATABASE() AND s.TABLE_NAME = 'orders' AND s.INDEX_NAME = 'idx_orders_arb_opp_no')
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'orders';

SELECT COLUMN_NAME, COLUMN_TYPE
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE()
  AND TABLE_NAME IN ('arb_binary_opportunity', 'orders')
  AND COLUMN_NAME IN ('arb_opp_no', 'arb_opp_id')
ORDER BY TABLE_NAME, COLUMN_NAME;