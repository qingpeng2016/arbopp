-- 套利结果 Lark 由 order_fill_sync 发出后标记 notify_sent=1
ALTER TABLE `orders`
  ADD COLUMN `notify_sent` tinyint(1) NOT NULL DEFAULT 0
    COMMENT '1=套利结果 order_webhook 已发送'
    AFTER `is_sim`;

ALTER TABLE `orders`
  ADD KEY `idx_orders_notify_pending` (`notify_sent`, `arb_opp_id`);
-- 实盘 orders 已切 arb_opp_no 关联时，由 migration_arb_opp_no.sql 重建 (notify_sent, arb_opp_no) 索引。