-- 终态补腿异常标记。POLY 盘口 404 等不可恢复情况置 1，补腿扫描永久跳过该机会。
ALTER TABLE `orders`
  ADD COLUMN `repair_blocked` tinyint(1) NOT NULL DEFAULT 0 COMMENT '1=补腿遇到终态异常，停止继续尝试' AFTER `success_notify_sent`;

ALTER TABLE `orders`
  ADD KEY `idx_orders_repair_blocked_arb_opp` (`repair_blocked`, `arb_opp_no`);
