-- 模拟盘标记：order_fill_sync 跳过 is_sim=1
ALTER TABLE `orders`
  ADD COLUMN `is_sim` tinyint(1) NOT NULL DEFAULT 0
    COMMENT '1=模拟盘订单，不回查交易所成交'
    AFTER `order_trigger`;

UPDATE `orders`
SET `is_sim` = 1
WHERE platform_order_id LIKE 'sim-%' OR client_order_id LIKE 'sim-%';

ALTER TABLE `orders`
  ADD KEY `idx_orders_is_sim` (`is_sim`, `sent_at`);