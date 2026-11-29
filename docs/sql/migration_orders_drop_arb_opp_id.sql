-- 已执行过 migration_arb_opp_no（arb_opp_no 在 arb_opp_id 后）时，单独删 orders.arb_opp_id。
ALTER TABLE `orders` DROP INDEX `idx_orders_notify_pending`;
ALTER TABLE `orders` DROP INDEX `idx_arb_order_opp`;
ALTER TABLE `orders` DROP COLUMN `arb_opp_id`;
ALTER TABLE `orders` ADD KEY `idx_orders_notify_pending` (`notify_sent`, `arb_opp_no`);