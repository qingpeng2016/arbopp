-- orders：区分本机主动下单 vs 内网 HEDGE 触发（RELAY_IN / RELAY_OUT）
ALTER TABLE `orders`
  ADD COLUMN `order_trigger` varchar(16) NOT NULL DEFAULT 'LOCAL'
    COMMENT 'LOCAL=本机Fire本机下单; RELAY_IN=内网HEDGE触发本机下单; RELAY_OUT=本机Fire对端代下'
    AFTER `status`;

UPDATE `orders`
SET `order_trigger` = 'RELAY_OUT'
WHERE UPPER(TRIM(`status`)) = 'ROUTED_PEER';

ALTER TABLE `orders`
  ADD KEY `idx_orders_trigger` (`order_trigger`, `sent_at`);