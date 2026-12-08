//go:build ignore

package main

import (
	"database/sql"
	"encoding/json"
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

	var extra sql.NullString
	var marketAPI sql.NullString
	if err := db.QueryRow(`SELECT extra_config, market_api_base_url FROM platform WHERE slug='FB' LIMIT 1`).Scan(&extra, &marketAPI); err != nil {
		panic(err)
	}
	var m map[string]any
	if extra.Valid {
		_ = json.Unmarshal([]byte(extra.String), &m)
	}
	tokenURL, _ := m["token_url"].(string)
	if tokenURL == "" && marketAPI.Valid {
		tokenURL = marketAPI.String
	}
	appBase, _ := m["app_api_base_url"].(string)

	var matchID int64
	rows, err := db.Query(`
SELECT mo.config FROM market_outcome mo
JOIN market m ON m.id = mo.market_id
WHERE m.platform = 'FB' AND mo.config IS NOT NULL
LIMIT 50`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var raw sql.NullString
			if rows.Scan(&raw) != nil || !raw.Valid {
				continue
			}
			var cfg map[string]any
			if json.Unmarshal([]byte(raw.String), &cfg) != nil {
				continue
			}
			for _, key := range []string{"match_id", "matchId"} {
				if v, ok := cfg[key]; ok {
					switch n := v.(type) {
					case float64:
						matchID = int64(n)
					case json.Number:
						matchID, _ = n.Int64()
					}
					if matchID > 0 {
						break
					}
				}
			}
			if matchID > 0 {
				break
			}
			if sel, ok := cfg["selection"].(map[string]any); ok {
				if v, ok := sel["match_id"]; ok {
					if n, ok := v.(float64); ok {
						matchID = int64(n)
					}
				}
			}
			if matchID > 0 {
				break
			}
		}
	}

	fmt.Printf("export TOKEN_URL=%q\n", tokenURL)
	fmt.Printf("export APP_BASE=%q\n", appBase)
	fmt.Printf("export MATCH_ID=%d\n", matchID)
}