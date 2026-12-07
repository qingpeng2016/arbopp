-- 在 migration_arb_opp_no.sql 报 Duplicate column / Can't DROP 时执行本脚本（可重复跑）。
-- 不删除已有列；仅补缺列、补缺索引，并仅在存在时删除 arb_opp_id / idx_arb_order_opp。

DELIMITER //

DROP PROCEDURE IF EXISTS `migrate_arb_opp_no_fixup`//

CREATE PROCEDURE `migrate_arb_opp_no_fixup`()
BEGIN
  DECLARE dbname VARCHAR(64);
  SET dbname = DATABASE();

  IF NOT EXISTS (
    SELECT 1 FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'arb_binary_opportunity' AND COLUMN_NAME = 'arb_opp_no'
  ) THEN
    ALTER TABLE `arb_binary_opportunity`
      ADD COLUMN `arb_opp_no` varchar(64) NOT NULL DEFAULT '' COMMENT 'Fire 前内存单号' AFTER `id`;
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'arb_binary_opportunity' AND INDEX_NAME = 'idx_arb_opp_no'
  ) THEN
    ALTER TABLE `arb_binary_opportunity` ADD KEY `idx_arb_opp_no` (`arb_opp_no`);
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND COLUMN_NAME = 'arb_opp_no'
  ) THEN
    ALTER TABLE `orders`
      ADD COLUMN `arb_opp_no` varchar(64) NOT NULL DEFAULT '' COMMENT 'arb_binary_opportunity.arb_opp_no' AFTER `strategy_type`;
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND INDEX_NAME = 'idx_orders_arb_opp_no'
  ) THEN
    ALTER TABLE `orders` ADD KEY `idx_orders_arb_opp_no` (`arb_opp_no`);
  END IF;

  IF EXISTS (
    SELECT 1 FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND INDEX_NAME = 'idx_arb_order_opp'
  ) THEN
    ALTER TABLE `orders` DROP INDEX `idx_arb_order_opp`;
  END IF;

  IF EXISTS (
    SELECT 1 FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND COLUMN_NAME = 'arb_opp_id'
  ) THEN
    IF EXISTS (
      SELECT 1 FROM information_schema.STATISTICS
      WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND INDEX_NAME = 'idx_orders_notify_pending'
    ) THEN
      ALTER TABLE `orders` DROP INDEX `idx_orders_notify_pending`;
    END IF;
    ALTER TABLE `orders` DROP COLUMN `arb_opp_id`;
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM information_schema.STATISTICS
    WHERE TABLE_SCHEMA = dbname AND TABLE_NAME = 'orders' AND INDEX_NAME = 'idx_orders_notify_pending'
  ) THEN
    ALTER TABLE `orders` ADD KEY `idx_orders_notify_pending` (`notify_sent`, `arb_opp_no`);
  END IF;
END//

DELIMITER ;

CALL `migrate_arb_opp_no_fixup`();
DROP PROCEDURE IF EXISTS `migrate_arb_opp_no_fixup`;