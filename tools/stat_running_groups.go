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
	db, _ := sql.Open("mysql", strings.TrimSpace(os.Getenv("MYSQL_DSN")))
	var desc sql.NullString
	_ = db.QueryRow(`SELECT description FROM stat_kv WHERE item_key='market_running_count_strategy' LIMIT 1`).Scan(&desc)
	if !desc.Valid {
		fmt.Println("no stat_kv market_running_count_strategy")
		return
	}
	var payload struct {
		Groups []struct {
			MapKey string `json:"map_key"`
			Count  int    `json:"count"`
		} `json:"groups"`
		Running int `json:"running"`
	}
	if err := json.Unmarshal([]byte(desc.String), &payload); err != nil {
		fmt.Println("parse err", err)
		fmt.Println(desc.String[:min(500, len(desc.String))])
		return
	}
	fmt.Println("running", payload.Running, "groups", len(payload.Groups))
	for i, g := range payload.Groups {
		fmt.Printf("%d %s\n", i+1, g.MapKey)
	}
}