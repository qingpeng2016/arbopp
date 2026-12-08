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
	db, _ := sql.Open("mysql", strings.TrimSpace(os.Getenv("MYSQL_DSN")))
	var pre string
	_ = db.QueryRow(`SELECT item_value FROM config_strategy WHERE group_name='strategy_entry' AND item_key='pre_event_scan_minutes' LIMIT 1`).Scan(&pre)
	if pre == "" {
		pre = "240"
	}
	fmt.Println("pre_event_minutes", pre)
	rows, _ := db.Query(`
SELECT mo.map_key, MIN(m.event_start_time),
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.match_id')) END) AS mid,
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.league_id')) END) AS lid
FROM market m
JOIN market_outcome mo ON mo.market_row_id = m.id AND m.platform = mo.platform
WHERE m.map_verified=1 AND mo.map_key IS NOT NULL
GROUP BY mo.map_key
HAVING COUNT(DISTINCT m.platform) >= 2
 AND SUM(m.platform='FB') > 0
 AND MIN(m.event_start_time) <= UTC_TIMESTAMP() + INTERVAL `+pre+` MINUTE
ORDER BY MIN(m.event_start_time)`)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var mk, st, mid, lid string
		rows.Scan(&mk, &st, &mid, &lid)
		n++
		fmt.Printf("%d\t%s\t%s\tfb_match=%s\tleague=%s\n", n, mk, st, mid, lid)
	}
	fmt.Println("total", n)
}