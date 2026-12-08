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
	db, err := sql.Open("mysql", strings.TrimSpace(os.Getenv("MYSQL_DSN")))
	if err != nil {
		panic(err)
	}
	var extra sql.NullString
	if err := db.QueryRow(`SELECT extra_config FROM platform WHERE slug='FB' LIMIT 1`).Scan(&extra); err != nil {
		panic(err)
	}
	m := map[string]any{}
	if extra.Valid && strings.TrimSpace(extra.String) != "" {
		_ = json.Unmarshal([]byte(extra.String), &m)
	}
	m["currency_id"] = 11
	bases := []string{"https://api.v4z22d.com", "https://a.y5q3.com", "https://api.447a9.com"}
	if raw, ok := m["app_api_base_urls"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok {
				bases = append(bases, s)
			}
		}
	}
	if s, ok := m["app_api_base_url"].(string); ok && s != "" {
		bases = append(bases, s)
	}
	seen := map[string]struct{}{}
	var uniq []string
	for _, b := range bases {
		b = strings.TrimRight(strings.TrimSpace(b), "/")
		if b == "" {
			continue
		}
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		uniq = append(uniq, b)
	}
	m["app_api_base_urls"] = uniq
	if _, ok := m["app_api_base_url"]; !ok {
		m["app_api_base_url"] = "https://a.y5q3.com"
	}
	out, _ := json.Marshal(m)
	_, err = db.Exec(`UPDATE platform SET extra_config=? WHERE slug='FB'`, string(out))
	if err != nil {
		panic(err)
	}
	fmt.Println("patched FB platform extra_config currency_id=11 bases:", uniq)
}