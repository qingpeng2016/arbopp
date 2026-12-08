// One-off: fix FB Football market_sync (drop live type=1, match_types [3,4]).
// Usage: source aiagent/.env && go run ./tools/patch_fb_market_category_218.go
package main

import (
	"database/sql"
	"fmt"
	"os"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	dsn := strings.TrimSpace(os.Getenv("MYSQL_DSN_18_176_194_218"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("MYSQL_DSN"))
	}
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "MYSQL_DSN required")
		os.Exit(1)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		fmt.Fprintln(os.Stderr, "ping:", err)
		os.Exit(1)
	}

	const q = `
UPDATE market_category
SET concurrency = 1,
    config_json = JSON_SET(
      JSON_SET(
        COALESCE(NULLIF(config_json, ''), '{"sport_id":1,"match_types":[3,4]}'),
        '$.match_types', CAST('[3,4]' AS JSON)
      ),
      '$.items', COALESCE(
        JSON_EXTRACT(COALESCE(NULLIF(config_json, ''), '{}'), '$.league_aliases'),
        JSON_ARRAY()
      )
    )
WHERE platform = 'FB' AND sub_category = 'Football'`
	res, err := db.Exec(q)
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		os.Exit(1)
	}
	n, _ := res.RowsAffected()
	fmt.Println("market_category updated rows:", n)

	var cfg sql.NullString
	err = db.QueryRow(`SELECT config_json FROM market_category WHERE platform='FB' AND sub_category='Football' LIMIT 1`).Scan(&cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "select:", err)
		os.Exit(1)
	}
	fmt.Println("config_json now:", cfg.String)
}