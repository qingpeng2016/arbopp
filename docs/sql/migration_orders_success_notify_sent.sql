-- 双平台真实成交后的套利结果通知幂等标志，包含后续 LEG_REPAIR 补腿。
ALTER TABLE `orders`
  ADD COLUMN `success_notify_sent` tinyint(1) NOT NULL DEFAULT 0
  COMMENT '1=双平台成交后的套利结果 order_webhook 已发送'
  AFTER `notify_sent`;

ALTER TABLE `orders`
  ADD KEY `idx_orders_success_notify_pending` (`success_notify_sent`, `arb_opp_no`);
