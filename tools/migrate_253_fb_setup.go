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
	db, err := sql.Open("mysql", strings.TrimSpace(os.Getenv("MYSQL_DSN")))
	if err != nil {
		panic(err)
	}
	defer db.Close()

	stmts := []struct {
		name string
		sql  string
	}{
		{
			"min_max_order_qty",
			`UPDATE config_strategy_threshold SET min_order_qty=10, max_order_qty=10, fb_min_stake=10
 WHERE min_order_qty IS NULL OR max_order_qty IS NULL OR fb_min_stake IS NULL LIMIT 1`,
		},
	}

	for _, item := range stmts {
		if _, err := db.Exec(item.sql); err != nil {
			fmt.Printf("skip %s: %v\n", item.name, err)
		} else {
			fmt.Printf("ok %s\n", item.name)
		}
	}

	var slug, extra string
	_ = db.QueryRow(`SELECT slug, IFNULL(extra_config,'') FROM platform WHERE slug='FB'`).Scan(&slug, &extra)
	fmt.Println("FB extra_config len", len(extra), "has_currency_id", strings.Contains(extra, "currency_id"))

	_ = db.QueryRow(`SELECT item_value FROM config_strategy WHERE group_name='strategy_entry' AND item_key='pre_event_scan_minutes'`).Scan(&slug)
	fmt.Println("pre_event_scan_minutes", slug)

	var n int
	_ = db.QueryRow(`
SELECT COUNT(*) FROM (
  SELECT mo.map_key FROM market m JOIN market_outcome mo ON mo.market_row_id=m.id
  WHERE m.map_verified=1 AND mo.map_key IS NOT NULL
  GROUP BY mo.map_key HAVING COUNT(DISTINCT m.platform)>=2 AND SUM(m.platform='FB')>0
) t`).Scan(&n)
	fmt.Println("fb_map_groups_total", n)
}