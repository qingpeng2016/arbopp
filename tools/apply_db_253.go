//go:build ignore

package main

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	dsn := strings.TrimSpace(os.Getenv("MYSQL_DSN"))
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		panic(err)
	}
	defer db.Close()

	exec := func(label, q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			fmt.Printf("FAIL %s: %v\n", label, err)
			return
		}
		fmt.Printf("OK %s\n", label)
	}

	minQ, maxQ, stake := 10.0, 10.0, 10.0
	if v := os.Getenv("MIN_ORDER_QTY"); v != "" {
		fmt.Sscanf(v, "%f", &minQ)
	}
	if v := os.Getenv("MAX_ORDER_QTY"); v != "" {
		fmt.Sscanf(v, "%f", &maxQ)
	}
	if v := os.Getenv("FB_MIN_STAKE"); v != "" {
		fmt.Sscanf(v, "%f", &stake)
	}

	exec("min_max_order_qty", `
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('min_order_qty', ?, 'DECIMAL', '最小下单份额（净兑付，两腿对齐）', 1),
  ('max_order_qty', ?, 'DECIMAL', '最大下单份额（卖一不足时截断）', 1)
ON DUPLICATE KEY UPDATE config_value=VALUES(config_value), status=VALUES(status), updated_at=NOW()`, minQ, maxQ)
	exec("drop_legacy_amount", `DELETE FROM config_strategy_threshold WHERE config_key IN ('min_amount', 'max_amount')`)
	exec("fb_min_stake", `
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES ('fb_min_stake', ?, 'DECIMAL', 'FB 最小投注本金', 1)
ON DUPLICATE KEY UPDATE config_value=VALUES(config_value), status=VALUES(status), updated_at=NOW()`, stake)

	exec("pre_event_240", `
INSERT INTO config_strategy (group_name, item_key, item_value, value_type, description, is_enabled)
VALUES ('strategy_entry', 'pre_event_scan_minutes', '240', 'DECIMAL', '赛前扫描分钟', 1)
ON DUPLICATE KEY UPDATE item_value='240', is_enabled=1, updated_at=NOW()`)

	// Ensure FB executor points at local daemon on 253.
	exec("fb_executor_config", `
UPDATE platform SET extra_config = JSON_SET(
  COALESCE(NULLIF(extra_config,''),'{}'),
  '$.executor_base_url', 'http://127.0.0.1:18080',
  '$.currency_id', 11,
  '$.app_api_base_url', 'https://a.y5q3.com',
  '$.app_api_base_urls', JSON_ARRAY('https://a.y5q3.com','https://api.v4z22d.com','https://api.447a9.com','https://api.p03ze.com')
) WHERE slug='FB'`)

	rows, _ := db.Query(`SELECT config_key, config_value FROM config_strategy_threshold
WHERE config_key IN ('min_order_qty','max_order_qty','fb_min_stake') ORDER BY config_key`)
	for rows.Next() {
		var k string
		var v float64
		rows.Scan(&k, &v)
		fmt.Printf("threshold %s=%v\n", k, v)
	}
	rows.Close()

	var pre string
	_ = db.QueryRow(`SELECT item_value FROM config_strategy WHERE group_name='strategy_entry' AND item_key='pre_event_scan_minutes'`).Scan(&pre)
	fmt.Println("pre_event_scan_minutes", pre)

	var extra string
	_ = db.QueryRow(`SELECT extra_config FROM platform WHERE slug='FB'`).Scan(&extra)
	fmt.Println("FB extra_config", extra)
}