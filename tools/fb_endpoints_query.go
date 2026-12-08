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
	var market, extra string
	err = db.QueryRow(`SELECT IFNULL(market_api_base_url,''), IFNULL(extra_config,'') FROM platform WHERE slug='FB'`).Scan(&market, &extra)
	if err != nil {
		panic(err)
	}
	fmt.Println(market)
	var m map[string]any
	_ = json.Unmarshal([]byte(extra), &m)
	if v, ok := m["app_api_base_url"].(string); ok {
		fmt.Println(v)
	}
	if v, ok := m["token_url"].(string); ok {
		fmt.Println(v)
	}
}