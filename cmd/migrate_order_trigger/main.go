// 在多台策略库上添加 orders.order_trigger（读 conf/db.txt 里的 host）
package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	gmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func main() {
	user, pass, dbName, hosts, err := parseDBTxt("conf/db.txt")
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse db.txt: %v\n", err)
		os.Exit(1)
	}
	if len(hosts) == 0 {
		fmt.Fprintln(os.Stderr, "no hosts in db.txt")
		os.Exit(1)
	}
	ok := 0
	for _, host := range hosts {
		if err := migrateHost(user, pass, dbName, host); err != nil {
			fmt.Printf("FAIL %s: %v\n", host, err)
			continue
		}
		fmt.Printf("OK %s order_trigger\n", host)
		ok++
	}
	if ok == 0 {
		os.Exit(1)
	}
}

func migrateHost(user, pass, dbName, host string) error {
	dsn := fmt.Sprintf("%s:%s@tcp(%s:3306)/%s?charset=utf8mb4&parseTime=true&loc=UTC",
		user, pass, host, dbName)
	db, err := gorm.Open(gmysql.Open(dsn), &gorm.Config{})
	if err != nil {
		return err
	}
	if !hasTable(db, "orders") {
		return fmt.Errorf("table orders missing")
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
	var n int64
	db.Raw(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'orders' AND column_name = 'order_trigger'`).Scan(&n)
	if n == 0 {
		return fmt.Errorf("column not present after migrate")
	}
	return nil
}

func parseDBTxt(path string) (user, pass, dbName string, hosts []string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", "", nil, err
	}
	defer f.Close()
	seen := make(map[string]struct{})
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "user:") {
			user = unquoteYAML(line[strings.Index(line, `"`):])
		}
		if strings.HasPrefix(line, "password:") {
			pass = unquoteYAML(line[strings.Index(line, `"`):])
		}
		if strings.HasPrefix(line, "db_name:") {
			dbName = unquoteYAML(line[strings.Index(line, `"`):])
		}
		if strings.HasPrefix(line, "host:") {
			h := unquoteYAML(line[strings.Index(line, `"`):])
			if h != "" {
				if _, dup := seen[h]; !dup {
					seen[h] = struct{}{}
					hosts = append(hosts, h)
				}
			}
		}
	}
	return user, pass, dbName, hosts, sc.Err()
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	return strings.Trim(s, `"`)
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