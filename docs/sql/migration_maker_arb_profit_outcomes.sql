-- maker_arb 利润拆成两种赛果：最小、最大、平均，以及相对结算时间的年化。
-- 年化率 1 = 100%。profit_usdc 与最小利润相同，是份额少的一边赢时的结果。
ALTER TABLE `maker_arb_profit`
  ADD COLUMN `min_profit_usdc` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '最差赛果利润' AFTER `profit_usdc`,
  ADD COLUMN `max_profit_usdc` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '最好赛果利润' AFTER `min_profit_usdc`,
  ADD COLUMN `avg_profit_usdc` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '两种赛果的平均利润' AFTER `max_profit_usdc`,
  ADD COLUMN `min_annualized_rate` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '最差利润年化，1=100%' AFTER `avg_profit_usdc`,
  ADD COLUMN `max_annualized_rate` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '最好利润年化，1=100%' AFTER `min_annualized_rate`,
  ADD COLUMN `avg_annualized_rate` decimal(20,8) NOT NULL DEFAULT 0 COMMENT '平均利润年化，1=100%' AFTER `max_annualized_rate`,
  ADD COLUMN `settle_at` datetime DEFAULT NULL COMMENT '场次结束时间，年化的终点' AFTER `avg_annualized_rate`,
  ADD COLUMN `hold_seconds` int NOT NULL DEFAULT 0 COMMENT '成交到结算的秒数' AFTER `settle_at`;
