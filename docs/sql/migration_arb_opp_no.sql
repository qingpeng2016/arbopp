-- Fire 前内存业务单号（ALL / 双节点）：orders 仅 arb_opp_no 关联机会表；机会表仍保留自增 id。
--
-- 若已报 Duplicate column 'arb_opp_no' 或 Can't DROP idx_arb_order_opp / arb_opp_id：
--   不要重复跑本文件后半段；改跑 migration_arb_opp_no_fixup.sql，再用 migration_arb_opp_no_verify.sql 自检。
-- 全新库按序执行；部分执行过的库只用 fixup。
ALTER TABLE `arb_binary_opportunity`
  ADD COLUMN `arb_opp_no` varchar(64) NOT NULL DEFAULT '' COMMENT 'Fire 前内存单号' AFTER `id`,
  ADD KEY `idx_arb_opp_no` (`arb_opp_no`);

ALTER TABLE `orders`
  ADD COLUMN `arb_opp_no` varchar(64) NOT NULL DEFAULT '' COMMENT 'arb_binary_opportunity.arb_opp_no' AFTER `strategy_type`,
  ADD KEY `idx_orders_arb_opp_no` (`arb_opp_no`);

ALTER TABLE `orders` DROP INDEX `idx_orders_notify_pending`;
ALTER TABLE `orders` DROP INDEX `idx_arb_order_opp`;
ALTER TABLE `orders` DROP COLUMN `arb_opp_id`;
ALTER TABLE `orders` ADD KEY `idx_orders_notify_pending` (`notify_sent`, `arb_opp_no`);