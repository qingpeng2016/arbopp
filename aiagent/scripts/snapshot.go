// Command snapshot: 只读拉库摘要，供 arbopp 自迭代 Agent 与订单哨兵使用。
//
//	go run ./aiagent/scripts/snapshot.go           # 人类可读审计快照
//	go run ./aiagent/scripts/snapshot.go -watch    # 哨兵模式：stdout 机器行
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	dsn := strings.TrimSpace(os.Getenv("MYSQL_DSN"))
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "MYSQL_DSN required (see aiagent/.env)")
		os.Exit(1)
	}
	watch := false
	for _, a := range os.Args[1:] {
		if a == "-watch" {
			watch = true
		}
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	db.SetConnMaxLifetime(30 * time.Second)
	if err := db.Ping(); err != nil {
		fmt.Fprintln(os.Stderr, "ping:", err)
		os.Exit(1)
	}

	if watch {
		runWatch(db)
		return
	}
	runAudit(db)
}

func runWatch(db *sql.DB) {
	last, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("LAST_ORDER_ID")), 10, 64)
	mode := strings.ToUpper(strings.TrimSpace(os.Getenv("WATCH_STRATEGY_MODE")))
	legacyStrategy := strings.TrimSpace(os.Getenv("WATCH_STRATEGY_TYPE"))
	isSimMode := strings.ToLower(strings.TrimSpace(os.Getenv("WATCH_IS_SIM")))
	if isSimMode == "" {
		isSimMode = "all"
	}

	q := `SELECT id, arb_opp_no, is_sim FROM orders WHERE id > ?`
	args := []any{last}
	if mode != "" && mode != "ALL" {
		q += ` AND strategy_mode = ?`
		args = append(args, mode)
	} else if mode == "" && legacyStrategy != "" && !strings.EqualFold(legacyStrategy, "maker_arb") && !strings.EqualFold(legacyStrategy, "all") {
		q += ` AND strategy_type = ?`
		args = append(args, legacyStrategy)
	}
	switch isSimMode {
	case "sim":
		q += ` AND is_sim = 1`
	case "live":
		q += ` AND is_sim = 0`
	}
	q += ` ORDER BY id ASC LIMIT 200`

	rows, err := db.Query(q, args...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer rows.Close()

	type hit struct {
		ID  int64  `json:"id"`
		Opp string `json:"arb_opp_no"`
		Sim int    `json:"is_sim"`
	}
	var hits []hit
	var maxID int64 = last
	seen := map[string]bool{}
	var opps []string
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.ID, &h.Opp, &h.Sim); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		hits = append(hits, h)
		if h.ID > maxID {
			maxID = h.ID
		}
		if h.Opp != "" && !seen[h.Opp] {
			seen[h.Opp] = true
			opps = append(opps, h.Opp)
		}
	}
	if len(hits) == 0 {
		fmt.Println("NO_NEW")
		return
	}
	b, _ := json.Marshal(opps)
	fmt.Printf("MAX_ID=%d\n", maxID)
	fmt.Printf("NEW_OPPS=%s\n", string(b))
	fmt.Printf("HIT_COUNT=%d\n", len(hits))
}

func runAudit(db *sql.DB) {
	var now string
	_ = db.QueryRow(`SELECT NOW()`).Scan(&now)
	fmt.Println("=== aiagent snapshot ===")
	fmt.Println("db_now", now)

	fmt.Println("\n--- bot_schedule_config ---")
	if rows, err := db.Query(`SELECT module, task_name, interval_seconds, is_enabled, COALESCE(is_strategy_enabled,1), COALESCE(last_live_time,'') FROM bot_schedule_config ORDER BY is_enabled DESC, task_name`); err == nil {
		for rows.Next() {
			var mod, name, last string
			var iv float64
			var en, stEn int
			_ = rows.Scan(&mod, &name, &iv, &en, &stEn, &last)
			fmt.Printf("mod=%s task=%s iv=%.0fs en=%d strat_en=%d last=%s\n", mod, name, iv, en, stEn, last)
		}
		rows.Close()
	}

	fmt.Println("\n--- config_strategy_marker (active) ---")
	rows, err := db.Query(`SELECT id, config_key, config_value, updated_at FROM config_strategy_marker WHERE status = 1 ORDER BY id`)
	must(err)
	for rows.Next() {
		var id int
		var k, v, u string
		_ = rows.Scan(&id, &k, &v, &u)
		fmt.Printf("%d %s=%s upd=%s\n", id, k, v, u)
	}
	rows.Close()

	var oc int
	_ = db.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&oc)
	fmt.Println("\n--- orders ---")
	fmt.Println("total", oc)

	rows, err = db.Query(`
SELECT COALESCE(strategy_mode,''), COALESCE(strategy_type,''), status, COUNT(*), SUM(is_sim)
FROM orders WHERE created_at >= DATE_SUB(NOW(), INTERVAL 24 HOUR)
GROUP BY strategy_mode, strategy_type, status ORDER BY COUNT(*) DESC`)
	if err == nil {
		for rows.Next() {
			var mode, st, status string
			var n, sim int
			_ = rows.Scan(&mode, &st, &status, &n, &sim)
			fmt.Printf("24h mode=%s strat=%s st=%s rows=%d sim=%d\n", mode, st, status, n, sim)
		}
		rows.Close()
	}

	fmt.Println("\n--- last 8 arb pairs ---")
	rows, err = db.Query(`
SELECT arb_opp_no, COALESCE(MAX(strategy_mode),''), COALESCE(MAX(strategy_type),''), map_key, MIN(created_at), COUNT(*), SUM(is_sim)
FROM orders GROUP BY arb_opp_no, map_key ORDER BY MAX(id) DESC LIMIT 8`)
	must(err)
	type pairMeta struct {
		Opp, Mode, Strat, MK, Created string
		N, SimSum                     int
	}
	var metas []pairMeta
	for rows.Next() {
		var m pairMeta
		_ = rows.Scan(&m.Opp, &m.Mode, &m.Strat, &m.MK, &m.Created, &m.N, &m.SimSum)
		metas = append(metas, m)
		fmt.Printf("opp=%s mode=%s strat=%s legs=%d sim_sum=%d at=%s mk=%s\n",
			trunc(m.Opp, 36), m.Mode, m.Strat, m.N, m.SimSum, m.Created, trunc(m.MK, 48))
	}
	rows.Close()

	for _, m := range metas {
		fmt.Printf("\n## legs %s\n", m.Opp)
		r2, err := db.Query(`
SELECT id, is_sim, side_no, platform, side, action, price, qty, trade_price, trade_qty, trade_amount, fee, status,
       LEFT(COALESCE(err_msg,''),60), LEFT(COALESCE(token_id,''),20)
FROM orders WHERE arb_opp_no=? ORDER BY side_no, id`, m.Opp)
		if err != nil {
			fmt.Println(err)
			continue
		}
		for r2.Next() {
			var id int64
			var sim, sideNo int
			var plat, side, action, status, errMsg, tok string
			var px, qty, tpx, tqty, tamt, fee float64
			_ = r2.Scan(&id, &sim, &sideNo, &plat, &side, &action, &px, &qty, &tpx, &tqty, &tamt, &fee, &status, &errMsg, &tok)
			fmt.Printf("  id=%d sim=%d #%d %s %s/%s px=%.4f qty=%.4f tpx=%.4f tqty=%.4f amt=%.4f fee=%.4f st=%s err=%q tok=%s\n",
				id, sim, sideNo, plat, side, action, px, qty, tpx, tqty, tamt, fee, status, errMsg, tok)
		}
		r2.Close()
	}

	var wsN int
	var wsMax sql.NullString
	_ = db.QueryRow(`SELECT COUNT(*), MAX(created_at) FROM market_order_book_ws`).Scan(&wsN, &wsMax)
	fmt.Println("\n--- ws ---")
	fmt.Println("rows", wsN, "max_created", wsMax.String)

	fmt.Println("\n=== end snapshot ===")
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
