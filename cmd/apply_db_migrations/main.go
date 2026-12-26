package main

import (
	"context"
	"fmt"
	"os"

	"github.com/gph-tech/fgmm-strategy-bitfinex/boot"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	"gorm.io/gorm"
)

func main() {
	_ = conf.NewCfg()
	db := boot.NewDBClient()
	ctx := context.Background()

	steps := []struct {
		name string
		fn   func(*gorm.DB) error
	}{
		{"backtest_task_tables", ensureBacktestTaskTables},
		{"backtest_orders", ensureBacktestOrders},
		{"backtest_manual_event", ensureBacktestManualEvent},
		{"backtest_task.progress", ensureBacktestTaskProgress},
		{"backtest_opp_uk", ensureBacktestOppUniqueKey},
		{"arb_opp_leg_info", ensureArbOppLegInfo},
		{"arb_opp_leg_slots", ensureArbOppLegSlots},
		{"arb_opp_qty_profit", ensureArbOppQtyProfit},
		{"bot stat_collect", ensureBotStatCollect},
		{"data_task.ingest_source", ensureDataTaskIngestSource},
		{"orders.fill_meta", ensureOrdersFillMeta},
		{"orders.trade_qty_amount", ensureOrdersTradeQtyAmount},
		{"orders.order_trigger", ensureOrdersOrderTrigger},
		{"orders.is_sim", ensureOrdersIsSim},
		{"orders.node", ensureOrdersNode},
		{"monitor_order", ensureMonitorOrder},
		{"orders.arb_opp_no", ensureOrdersArbOppNo},
		{"orders.time_list", ensureOrdersTimeList},
		{"orders.notify_sent", ensureOrdersNotifySent},
		{"orders.success_notify_sent", ensureOrdersSuccessNotifySent},
		{"bot order_fill_sync", ensureBotOrderFillSync},
		{"bot order_result_notify", ensureBotOrderResultNotify},
		{"arb_opp_profit_amount", ensureArbOppProfitAmount},
		{"node_config.drop_shared_mysql", ensureNodeConfigDropSharedMysql},
		{"bot_schedule.run_platform", ensureBotScheduleRunPlatform},
		{"platform.user_token", ensurePlatformUserToken},
	}

	for _, s := range steps {
		if err := s.fn(db.WithContext(ctx)); err != nil {
			fmt.Printf("FAIL %s: %v\n", s.name, err)
			os.Exit(1)
		}
		fmt.Printf("OK %s\n", s.name)
	}
	fmt.Println("done")
}

func ensureMonitorOrder(db *gorm.DB) error {
	return db.Exec(`
CREATE TABLE IF NOT EXISTS monitor_order LIKE orders`).Error
}

// ensureBacktestTaskTables creates the replay schema on installations that
// predate the backtest migrations. Registering the repositories without these
// tables leaves historical replay unusable.
func ensureBacktestTaskTables(db *gorm.DB) error {
	if err := db.Exec(`
CREATE TABLE IF NOT EXISTS backtest_task (
  id bigint unsigned NOT NULL AUTO_INCREMENT,
  map_key varchar(192) NOT NULL DEFAULT '',
  strategy_code varchar(32) NOT NULL DEFAULT 'strategy_entry',
  status varchar(24) NOT NULL DEFAULT 'pending',
  progress tinyint unsigned NOT NULL DEFAULT 0,
  error_text varchar(512) NOT NULL DEFAULT '',
  created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  KEY idx_backtest_task_status (status, strategy_code),
  KEY idx_backtest_task_map (map_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='历史盘口回放任务'`).Error; err != nil {
		return err
	}
	if err := db.Exec(`
CREATE TABLE IF NOT EXISTS backtest_arb_binary_opportunity (
  id bigint unsigned NOT NULL AUTO_INCREMENT,
  backtest_task_id bigint unsigned NOT NULL,
  opp_kind varchar(32) NOT NULL,
  map_key varchar(192) DEFAULT NULL,
  category varchar(200) DEFAULT NULL,
  sub_category varchar(200) DEFAULT NULL,
  competition varchar(64) DEFAULT NULL,
  competition_en varchar(128) DEFAULT NULL,
  leg_1_platform varchar(32) DEFAULT NULL,
  leg_1_info mediumtext NOT NULL,
  leg_1_order_books mediumtext NOT NULL,
  leg_2_platform varchar(32) DEFAULT NULL,
  leg_2_info mediumtext NOT NULL,
  leg_2_order_books mediumtext NOT NULL,
  leg_3_platform varchar(32) DEFAULT NULL,
  leg_3_info mediumtext NOT NULL,
  leg_3_order_books mediumtext NOT NULL,
  leg_1_best_ask decimal(20,8) DEFAULT NULL,
  leg_2_best_ask decimal(20,8) DEFAULT NULL,
  leg_3_best_ask decimal(20,8) DEFAULT NULL,
  total_cost decimal(20,8) NOT NULL,
  profit_space decimal(20,8) NOT NULL,
  arb_qty decimal(20,8) NOT NULL DEFAULT 0,
  arb_profit decimal(20,8) NOT NULL DEFAULT 0,
  arb_profit_amount decimal(20,8) NOT NULL DEFAULT 0,
  threshold_key varchar(64) NOT NULL,
  threshold_value decimal(20,8) NOT NULL,
  book_updated_at datetime DEFAULT NULL,
  snapshot_at datetime NOT NULL,
  snapshot_at_ms bigint NOT NULL DEFAULT 0,
  created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  KEY idx_bt_opp_task (backtest_task_id, snapshot_at),
  KEY idx_bt_opp_map (map_key, snapshot_at),
  KEY idx_bt_opp_snap_ms (backtest_task_id, snapshot_at_ms),
  UNIQUE KEY uk_bt_opp_snap_legs (backtest_task_id, snapshot_at_ms, opp_kind, map_key(96), total_cost)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='回测套利机会'`).Error; err != nil {
		return err
	}
	if err := db.Exec(`
INSERT INTO bot_schedule_config
  (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
SELECT 'less_one', 'backtest_replay', 5, 37, 1,
       '消费 backtest_task(pending)，按历史盘口重放 strategy_entry', 1, 1, 0
FROM DUAL
WHERE NOT EXISTS (SELECT 1 FROM bot_schedule_config WHERE module='less_one' AND task_name='backtest_replay')`).Error; err != nil {
		return err
	}
	return db.Exec(`UPDATE bot_schedule_config SET is_enabled=1, is_strategy_enabled=1 WHERE module='less_one' AND task_name='backtest_replay'`).Error
}

func ensureBacktestManualEvent(db *gorm.DB) error {
	if !hasTable(db, "backtest_manual_event") {
		if err := db.Exec(`
CREATE TABLE IF NOT EXISTS backtest_manual_event (
  id bigint unsigned NOT NULL AUTO_INCREMENT,
  event_type varchar(64) NOT NULL,
  payload json NOT NULL,
  status varchar(24) NOT NULL DEFAULT 'PENDING',
  result json DEFAULT NULL,
  error_text varchar(1024) NOT NULL DEFAULT '',
  created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  KEY idx_backtest_manual_event_status (status, id),
  KEY idx_backtest_manual_event_type (event_type, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='手动事件触发式回测'`).Error; err != nil {
			return err
		}
	}
	return db.Exec(`
INSERT INTO bot_schedule_config
  (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
SELECT 'less_one', 'manual_event_replay', 5, 38, 1,
       '消费 backtest_manual_event，验证策略分支', 1, 1, 0
FROM DUAL
WHERE NOT EXISTS (
  SELECT 1 FROM bot_schedule_config WHERE module = 'less_one' AND task_name = 'manual_event_replay'
)`).Error
}

func hasTable(db *gorm.DB, name string) bool {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, name).Scan(&n)
	return n > 0
}

func hasColumn(db *gorm.DB, table, col string) bool {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`, table, col).Scan(&n)
	return n > 0
}

func hasIndex(db *gorm.DB, table, index string) bool {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`, table, index).Scan(&n)
	return n > 0
}

func ensureBacktestOrders(db *gorm.DB) error {
	if hasTable(db, "backtest_orders") {
		return nil
	}
	// docs/sql/migration_backtest_orders.sql
	return db.Exec(`
CREATE TABLE IF NOT EXISTS backtest_orders (
  id bigint unsigned NOT NULL AUTO_INCREMENT,
  backtest_task_id bigint unsigned NOT NULL DEFAULT 0,
  strategy_type varchar(32) NOT NULL DEFAULT 'BINARY_YES_NO',
  arb_opp_id bigint unsigned NOT NULL,
  map_key varchar(192) NOT NULL,
  side_no tinyint unsigned NOT NULL,
  platform varchar(32) NOT NULL,
  platform_market_outcome_id varchar(255) NOT NULL DEFAULT '',
  token_id varchar(255) NOT NULL DEFAULT '',
  side varchar(8) NOT NULL,
  action varchar(16) NOT NULL DEFAULT 'BUY',
  price decimal(20,8) NOT NULL,
  qty decimal(20,8) NOT NULL,
  fill_qty decimal(20,8) NOT NULL DEFAULT 0,
  status varchar(32) NOT NULL,
  err_msg varchar(1024) NOT NULL DEFAULT '',
  sent_at datetime NOT NULL,
  created_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  KEY idx_backtest_orders_task (backtest_task_id, sent_at),
  KEY idx_backtest_orders_opp (arb_opp_id),
  KEY idx_backtest_orders_map_time (map_key, sent_at),
  KEY idx_backtest_orders_strategy (strategy_type, sent_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`).Error
}

func ensureBacktestTaskProgress(db *gorm.DB) error {
	if !hasTable(db, "backtest_task") {
		return nil
	}
	if hasColumn(db, "backtest_task", "progress") {
		return nil
	}
	return db.Exec(`ALTER TABLE backtest_task ADD COLUMN progress tinyint unsigned NOT NULL DEFAULT 0 COMMENT '回放进度 0-100' AFTER status`).Error
}

func ensureBacktestOppUniqueKey(db *gorm.DB) error {
	if !hasTable(db, "backtest_arb_binary_opportunity") {
		return nil
	}
	want := "uk_bt_opp_snap_legs"
	if hasIndex(db, "backtest_arb_binary_opportunity", want) {
		return nil
	}
	_ = db.Exec(`ALTER TABLE backtest_arb_binary_opportunity DROP INDEX uk_bt_opp_snap_legs`).Error
	return db.Exec(`ALTER TABLE backtest_arb_binary_opportunity ADD UNIQUE KEY uk_bt_opp_snap_legs (
    backtest_task_id, snapshot_at_ms, opp_kind, map_key(96), total_cost
  )`).Error
}

func ensureDataTaskIngestSource(db *gorm.DB) error {
	if !hasTable(db, "data_task") {
		return nil
	}
	if !hasColumn(db, "data_task", "ingest_source") {
		if err := db.Exec(`
ALTER TABLE data_task
  ADD COLUMN ingest_source varchar(16) NOT NULL DEFAULT 'pmdata'
    COMMENT 'pmdata|synthetic' AFTER id`).Error; err != nil {
			return err
		}
	}
	if !hasColumn(db, "data_task", "params") {
		if err := db.Exec(`
ALTER TABLE data_task
  ADD COLUMN params text NULL COMMENT 'JSON task overrides' AFTER map_key`).Error; err != nil {
			return err
		}
	}
	if hasColumn(db, "data_task", "task_type") {
		if err := db.Exec(`UPDATE data_task SET ingest_source = 'synthetic' WHERE task_type = 'synthetic_l2'`).Error; err != nil {
			return err
		}
		if err := db.Exec(`UPDATE data_task SET ingest_source = 'pmdata' WHERE task_type <> 'synthetic_l2'`).Error; err != nil {
			return err
		}
		if hasIndex(db, "data_task", "idx_data_task_status") {
			if err := db.Exec(`ALTER TABLE data_task DROP INDEX idx_data_task_status`).Error; err != nil {
				return err
			}
		}
		if err := db.Exec(`ALTER TABLE data_task DROP COLUMN task_type`).Error; err != nil {
			return err
		}
	}
	if !hasIndex(db, "data_task", "idx_data_task_ingest_status") {
		if err := db.Exec(`ALTER TABLE data_task ADD KEY idx_data_task_ingest_status (ingest_source, status)`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureArbOppLegInfo(db *gorm.DB) error {
	tables := []string{"arb_binary_opportunity", "backtest_arb_binary_opportunity"}
	for _, table := range tables {
		if !hasTable(db, table) {
			continue
		}
		// Current installations already use the normalized leg_1/2/3 schema.
		// The legacy yes/no/draw conversion below only applies to older tables.
		if hasColumn(db, table, "leg_1_info") {
			continue
		}
		if !hasColumn(db, table, "yes_info") {
			if err := db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN yes_info mediumtext NULL COMMENT 'YES 价腿 market/outcome/token 缩进 JSON' AFTER leg3_market_outcome_id,
  ADD COLUMN no_info mediumtext NULL AFTER yes_info,
  ADD COLUMN yes_order_books mediumtext NULL AFTER no_info,
  ADD COLUMN no_order_books mediumtext NULL AFTER yes_order_books`).Error; err != nil {
				return err
			}
			if err := db.Exec(`UPDATE ` + "`" + table + "`" + ` SET
  yes_info = COALESCE(yes_info, '{}\n'),
  no_info = COALESCE(no_info, '{}\n'),
  yes_order_books = COALESCE(yes_order_books, '{}\n'),
  no_order_books = COALESCE(no_order_books, '{}\n')`).Error; err != nil {
				return err
			}
			if err := db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  MODIFY COLUMN yes_info mediumtext NOT NULL,
  MODIFY COLUMN no_info mediumtext NOT NULL,
  MODIFY COLUMN yes_order_books mediumtext NOT NULL,
  MODIFY COLUMN no_order_books mediumtext NOT NULL`).Error; err != nil {
				return err
			}
		}
		if hasColumn(db, table, "outcomes_json") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` DROP COLUMN outcomes_json`).Error
		}
		if hasColumn(db, table, "order_books_json") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` DROP COLUMN order_books_json`).Error
		}
		if table == "arb_binary_opportunity" && hasIndex(db, table, "idx_arb_binary_leg_outcomes") {
			_ = db.Exec(`ALTER TABLE arb_binary_opportunity DROP INDEX idx_arb_binary_leg_outcomes`).Error
		}
		if hasColumn(db, table, "yes_market_outcome_id") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` DROP COLUMN yes_market_outcome_id`).Error
		}
		if hasColumn(db, table, "no_market_outcome_id") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` DROP COLUMN no_market_outcome_id`).Error
		}
		if table == "backtest_arb_binary_opportunity" && hasColumn(db, table, "yes_info") {
			if hasIndex(db, table, "uk_bt_opp_snap_legs") {
				_ = db.Exec(`ALTER TABLE backtest_arb_binary_opportunity DROP INDEX uk_bt_opp_snap_legs`).Error
			}
			if !hasIndex(db, table, "uk_bt_opp_snap_legs") {
				_ = db.Exec(`ALTER TABLE backtest_arb_binary_opportunity ADD UNIQUE KEY uk_bt_opp_snap_legs (
          backtest_task_id, snapshot_at_ms, opp_kind, map_key(96), total_cost
        )`).Error
			}
		}
		if !hasColumn(db, table, "draw_info") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN draw_info mediumtext NULL AFTER no_order_books,
  ADD COLUMN draw_order_books mediumtext NULL AFTER draw_info,
  ADD COLUMN draw_best_ask decimal(20,8) NULL AFTER no_best_ask`).Error
			_ = db.Exec(`UPDATE ` + "`" + table + "`" + ` SET draw_info='{}\n', draw_order_books='{}\n' WHERE draw_info IS NULL`).Error
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` MODIFY draw_info mediumtext NOT NULL, MODIFY draw_order_books mediumtext NOT NULL`).Error
		}
		if hasColumn(db, table, "leg3_market_outcome_id") {
			_ = db.Exec(`ALTER TABLE ` + "`" + table + "`" + ` DROP COLUMN leg3_market_outcome_id`).Error
		}
	}
	return nil
}

func ensureArbOppQtyProfit(db *gorm.DB) error {
	tables := []string{"arb_binary_opportunity", "backtest_arb_binary_opportunity"}
	for _, table := range tables {
		if !hasTable(db, table) {
			continue
		}
		if hasColumn(db, table, "arb_qty") {
			continue
		}
		q := `ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN arb_qty decimal(20,8) NOT NULL DEFAULT 0 COMMENT '各腿卖一挂单量最小值（可套利份数上限）' AFTER profit_space,
  ADD COLUMN arb_profit decimal(20,8) NOT NULL DEFAULT 0 COMMENT '套利金额 arb_qty * profit_space' AFTER arb_qty`
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureArbOppLegSlots(db *gorm.DB) error {
	tables := []string{"arb_binary_opportunity", "backtest_arb_binary_opportunity"}
	for _, table := range tables {
		if !hasTable(db, table) {
			continue
		}
		if hasColumn(db, table, "leg_1_info") || !hasColumn(db, table, "draw_info") {
			continue
		}
		q := `ALTER TABLE ` + "`" + table + "`" + `
  CHANGE COLUMN draw_info leg_1_info mediumtext NOT NULL COMMENT '组合腿1 JSON',
  CHANGE COLUMN draw_order_books leg_1_order_books mediumtext NOT NULL,
  CHANGE COLUMN draw_best_ask leg_1_best_ask decimal(20,8) NULL,
  CHANGE COLUMN yes_info leg_2_info mediumtext NOT NULL,
  CHANGE COLUMN yes_order_books leg_2_order_books mediumtext NOT NULL,
  CHANGE COLUMN yes_best_ask leg_2_best_ask decimal(20,8) NULL,
  CHANGE COLUMN no_info leg_3_info mediumtext NOT NULL,
  CHANGE COLUMN no_order_books leg_3_order_books mediumtext NOT NULL,
  CHANGE COLUMN no_best_ask leg_3_best_ask decimal(20,8) NULL`
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureBotStatCollect(db *gorm.DB) error {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM bot_schedule_config WHERE module='less_one' AND task_name='stat_collect'`).Scan(&n)
	if n > 0 {
		return nil
	}
	return db.Exec(`
INSERT INTO bot_schedule_config (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
VALUES ('less_one', 'stat_collect', 300, 25, 1, '刷新 stat_kv', 1, 1, 0)`).Error
}

func ensureBotOrderFillSync(db *gorm.DB) error {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM bot_schedule_config WHERE module='less_one' AND task_name='order_fill_sync'`).Scan(&n)
	if n > 0 {
		return nil
	}
	return db.Exec(`
INSERT INTO bot_schedule_config (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
VALUES ('less_one', 'order_fill_sync', 30, 45, 1, '回查 Poly/Predict/SX 成交，补全 orders.trade_qty/trade_price/trade_amount/status/fee', 1, 1, 0)`).Error
}

// ensureBotOrderResultNotify 注册独立的成交结果扫描任务，默认每秒检查一次。
func ensureBotOrderResultNotify(db *gorm.DB) error {
	var n int64
	db.Raw(`SELECT COUNT(*) FROM bot_schedule_config WHERE module='less_one' AND task_name='order_result_notify'`).Scan(&n)
	if n > 0 {
		return nil
	}
	return db.Exec(`
INSERT INTO bot_schedule_config (module, task_name, interval_seconds, exe_sort, concurrency, description, is_enabled, is_strategy_enabled, is_primary_machine_run)
VALUES ('less_one', 'order_result_notify', 1, 46, 1, '扫描双平台成交结果并发送套利盈亏通知', 1, 1, 0)`).Error
}

func ensureArbOppProfitAmount(db *gorm.DB) error {
	for _, table := range []string{"arb_binary_opportunity", "backtest_arb_binary_opportunity"} {
		if !hasTable(db, table) {
			continue
		}
		if hasColumn(db, table, "arb_profit_amount") {
			continue
		}
		q := `ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN arb_profit_amount decimal(20,8) NOT NULL DEFAULT 0 COMMENT '实盘套利利润：min(平台成交量)-总花费' AFTER arb_profit`
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureOrdersFillMeta(db *gorm.DB) error {
	for _, table := range []string{"orders", "backtest_orders"} {
		if !hasTable(db, table) {
			continue
		}
		if !hasColumn(db, table, "client_order_id") {
			if err := db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN client_order_id varchar(64) NOT NULL DEFAULT '' COMMENT '本地生成的客户端单号' AFTER token_id`).Error; err != nil {
				return err
			}
		}
		if !hasColumn(db, table, "platform_order_id") {
			if err := db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN platform_order_id varchar(128) NOT NULL DEFAULT '' COMMENT '平台返回订单 ID/hash' AFTER client_order_id`).Error; err != nil {
				return err
			}
		}
		afterQty := "fill_qty"
		if table == "orders" && hasColumn(db, table, "trade_qty") {
			afterQty = "trade_qty"
		}
		if !hasColumn(db, table, "fee") {
			if err := db.Exec(`ALTER TABLE ` + "`" + table + "`" + `
  ADD COLUMN fee decimal(20,8) NOT NULL DEFAULT 0 COMMENT '手续费（结算币）' AFTER ` + afterQty).Error; err != nil {
				return err
			}
		}
		if table == "orders" {
			if !hasIndex(db, table, "idx_orders_client_oid") {
				_ = db.Exec(`ALTER TABLE orders ADD KEY idx_orders_client_oid (client_order_id)`).Error
			}
			if !hasIndex(db, table, "idx_orders_platform_oid") {
				_ = db.Exec(`ALTER TABLE orders ADD KEY idx_orders_platform_oid (platform, platform_order_id)`).Error
			}
		}
	}
	return nil
}

// ensureOrdersTradeQtyAmount：fill_qty→trade_qty；补 trade_price / trade_amount。
func ensureOrdersTradeQtyAmount(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	if hasColumn(db, "orders", "fill_qty") && !hasColumn(db, "orders", "trade_qty") {
		if err := db.Exec(`ALTER TABLE orders
  CHANGE COLUMN fill_qty trade_qty decimal(20,8) NOT NULL DEFAULT 0 COMMENT '实际成交份额（回补；无成交为 0）'`).Error; err != nil {
			return err
		}
	}
	if !hasColumn(db, "orders", "trade_price") {
		after := "trade_qty"
		if !hasColumn(db, "orders", "trade_qty") {
			after = "qty"
		}
		if err := db.Exec(`ALTER TABLE orders
  ADD COLUMN trade_price decimal(20,8) NOT NULL DEFAULT 0 COMMENT '实际成交均价（回补；无成交为 0）' AFTER ` + after).Error; err != nil {
			return err
		}
	}
	if !hasColumn(db, "orders", "trade_amount") {
		if err := db.Exec(`ALTER TABLE orders
  ADD COLUMN trade_amount decimal(20,8) NOT NULL DEFAULT 0 COMMENT '实际成交金额=trade_price*trade_qty' AFTER trade_price`).Error; err != nil {
			return err
		}
	}
	_ = db.Exec(`UPDATE orders SET trade_amount = ROUND(trade_price * trade_qty, 8)
WHERE trade_qty > 0 AND trade_price > 0 AND trade_amount = 0`).Error
	return nil
}

func ensureOrdersOrderTrigger(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	if !hasColumn(db, "orders", "order_trigger") {
		q := `ALTER TABLE orders
  ADD COLUMN order_trigger varchar(16) NOT NULL DEFAULT 'LOCAL'
    COMMENT 'LOCAL=本机Fire本机下单; RELAY_IN=内网HEDGE触发本机下单; RELAY_OUT=本机Fire对端代下'
    AFTER status`
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	_ = db.Exec(`UPDATE orders SET order_trigger = 'RELAY_OUT'
WHERE UPPER(TRIM(status)) = 'ROUTED_PEER' AND UPPER(TRIM(order_trigger)) = 'LOCAL'`).Error
	if !hasIndex(db, "orders", "idx_orders_trigger") {
		if err := db.Exec(`ALTER TABLE orders ADD KEY idx_orders_trigger (order_trigger, sent_at)`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureOrdersIsSim(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	if !hasColumn(db, "orders", "is_sim") {
		q := `ALTER TABLE orders
  ADD COLUMN is_sim tinyint(1) NOT NULL DEFAULT 0
    COMMENT '1=模拟盘订单，不回查交易所成交'
    AFTER order_trigger`
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	_ = db.Exec(`UPDATE orders SET is_sim = 1
WHERE is_sim = 0 AND (platform_order_id LIKE 'sim-%' OR client_order_id LIKE 'sim-%')`).Error
	if !hasIndex(db, "orders", "idx_orders_is_sim") {
		if err := db.Exec(`ALTER TABLE orders ADD KEY idx_orders_is_sim (is_sim, sent_at)`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureOrdersNode(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	if !hasColumn(db, "orders", "node") {
		after := "is_sim"
		if !hasColumn(db, "orders", "is_sim") {
			after = "order_trigger"
		}
		q := `ALTER TABLE orders
  ADD COLUMN node varchar(16) NOT NULL DEFAULT ''
    COMMENT '写单节点，同 conf.GetRunNode()'
    AFTER ` + after
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	if !hasIndex(db, "orders", "idx_orders_node") {
		if err := db.Exec(`ALTER TABLE orders ADD KEY idx_orders_node (node, sent_at)`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureBotScheduleRunPlatform(db *gorm.DB) error {
	if !hasTable(db, "bot_schedule_config") {
		return nil
	}
	if hasColumn(db, "bot_schedule_config", "run_platform") {
		return nil
	}
	return db.Exec(`ALTER TABLE bot_schedule_config
  ADD COLUMN run_platform json DEFAULT NULL COMMENT '允许运行的节点列表 JSON' AFTER is_primary_machine_run`).Error
}

func ensureNodeConfigDropSharedMysql(db *gorm.DB) error {
	if !hasTable(db, "node_config") {
		return nil
	}
	if hasColumn(db, "node_config", "is_mysql_primary") {
		if err := db.Exec(`ALTER TABLE node_config DROP COLUMN is_mysql_primary`).Error; err != nil {
			return err
		}
	}
	if hasColumn(db, "node_config", "shared_mysql_host") {
		if err := db.Exec(`ALTER TABLE node_config DROP COLUMN shared_mysql_host`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureOrdersTimeList(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	if hasColumn(db, "orders", "time_list") {
		return nil
	}
	after := "arb_opp_no"
	if !hasColumn(db, "orders", "arb_opp_no") {
		after = "strategy_type"
	}
	return db.Exec(`ALTER TABLE orders
  ADD COLUMN time_list text NULL COMMENT 'ordertimelist.TimeList JSON' AFTER ` + after).Error
}

func ensureOrdersArbOppNo(db *gorm.DB) error {
	if hasTable(db, "arb_binary_opportunity") && !hasColumn(db, "arb_binary_opportunity", "arb_opp_no") {
		if err := db.Exec(`ALTER TABLE arb_binary_opportunity
  ADD COLUMN arb_opp_no varchar(64) NOT NULL DEFAULT '' COMMENT 'Fire 前内存单号' AFTER id,
  ADD KEY idx_arb_opp_no (arb_opp_no)`).Error; err != nil {
			return err
		}
	}
	if !hasTable(db, "orders") {
		return nil
	}
	if !hasColumn(db, "orders", "arb_opp_no") {
		if err := db.Exec(`ALTER TABLE orders
  ADD COLUMN arb_opp_no varchar(64) NOT NULL DEFAULT '' COMMENT 'arb_binary_opportunity.arb_opp_no' AFTER strategy_type,
  ADD KEY idx_orders_arb_opp_no (arb_opp_no)`).Error; err != nil {
			return err
		}
	}
	if hasColumn(db, "orders", "arb_opp_id") {
		if hasIndex(db, "orders", "idx_orders_notify_pending") {
			_ = db.Exec(`ALTER TABLE orders DROP INDEX idx_orders_notify_pending`).Error
		}
		if hasIndex(db, "orders", "idx_arb_order_opp") {
			_ = db.Exec(`ALTER TABLE orders DROP INDEX idx_arb_order_opp`).Error
		}
		if err := db.Exec(`ALTER TABLE orders DROP COLUMN arb_opp_id`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureOrdersNotifySent(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	after := "is_sim"
	if !hasColumn(db, "orders", "is_sim") {
		after = "order_trigger"
	}
	if !hasColumn(db, "orders", "notify_sent") {
		q := `ALTER TABLE orders
  ADD COLUMN notify_sent tinyint(1) NOT NULL DEFAULT 0
    COMMENT '1=套利结果 order_webhook 已发送'
    AFTER ` + after
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	if !hasIndex(db, "orders", "idx_orders_notify_pending") {
		var q string
		switch {
		case hasColumn(db, "orders", "arb_opp_no"):
			q = `ALTER TABLE orders ADD KEY idx_orders_notify_pending (notify_sent, arb_opp_no)`
		case hasColumn(db, "orders", "arb_opp_id"):
			q = `ALTER TABLE orders ADD KEY idx_orders_notify_pending (notify_sent, arb_opp_id)`
		default:
			return nil
		}
		if err := db.Exec(q).Error; err != nil {
			return err
		}
	}
	return nil
}

// ensureOrdersSuccessNotifySent 为双平台成交结果建立独立幂等标志，补腿追加新行时仍能避免重复通知。
func ensureOrdersSuccessNotifySent(db *gorm.DB) error {
	if !hasTable(db, "orders") {
		return nil
	}
	after := "notify_sent"
	if !hasColumn(db, "orders", "notify_sent") {
		after = "node"
	}
	if !hasColumn(db, "orders", "success_notify_sent") {
		if err := db.Exec(`ALTER TABLE orders
  ADD COLUMN success_notify_sent tinyint(1) NOT NULL DEFAULT 0
    COMMENT '1=双平台成交后的套利结果 order_webhook 已发送'
    AFTER ` + after).Error; err != nil {
			return err
		}
	}
	if !hasIndex(db, "orders", "idx_orders_success_notify_pending") {
		if err := db.Exec(`ALTER TABLE orders ADD KEY idx_orders_success_notify_pending (success_notify_sent, arb_opp_no)`).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensurePlatformUserToken(db *gorm.DB) error {
	if !hasTable(db, "platform") || hasColumn(db, "platform", "user_token") {
		return nil
	}
	return db.Exec(`ALTER TABLE platform ADD COLUMN user_token TEXT NULL COMMENT 'FB 登录 user-token 与 api_base（JSON），策略定时读入内存'`).Error
}
